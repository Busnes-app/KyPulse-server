package sso

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/kypulse-server/internal/config"
	"github.com/Busnes-app/kypulse-server/internal/crypto"
	"github.com/Busnes-app/kypulse-server/internal/store"
	"github.com/Busnes-app/kypulse-server/internal/testdb"
)

// A stale delivery that passed the window check but waited behind the apply lock until its
// window closed must be refused, not allowed to prune the newer fence and apply.
func TestSyncWebhookRechecksTheWindowUnderTheLock(t *testing.T) {
	st, err := store.Open(context.Background(), testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const secret = "webhook-secret-999"
	k := NewKySignOnClient(config.SSOConfig{KySignOnHMACSecret: secret}, st)
	base := time.Now().Truncate(time.Second)
	send := func(p KySignOnSyncPayload) error {
		body, _ := json.Marshal(p)
		return k.HandleSyncWebhook(context.Background(), body, crypto.ComputeHMACSHA256(body, secret))
	}
	k.now = func() time.Time { return base.Add(time.Second) }
	demoted := KySignOnSyncPayload{Event: "user.updated", ID: "ext-race", Username: "ann", Role: "viewer", Status: "active", Timestamp: base.Add(time.Second).Unix()}
	if err := send(demoted); err != nil {
		t.Fatal(err)
	}
	// The promotion is checked at base+299s, then gets the lock at base+302s.
	calls := 0
	k.now = func() time.Time {
		calls++
		if calls == 1 {
			return base.Add(299 * time.Second)
		}
		return base.Add(302 * time.Second)
	}
	promoted := demoted
	promoted.Role, promoted.Timestamp = "admin", base.Unix()
	if err := send(promoted); err == nil {
		t.Fatal("a delivery whose window closed while it waited was applied")
	}
	if u, _ := st.Users().GetUserBySSO(context.Background(), "kysignon", "ext-race"); u.Role != store.RoleViewer {
		t.Fatalf("stale promotion applied: %q", u.Role)
	}
}

// The legacy format may end an installer-owned identity's access, but never promote,
// rename or reactivate it: the installer directory governs those.
func TestLegacySyncLeavesInstallerOwnedIdentitiesToTheDirectory(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const secret, issuer = "webhook-secret-999", "https://identity.example.test"
	k := NewKySignOnClient(config.SSOConfig{KySignOnIssuer: issuer, KySignOnHMACSecret: secret}, st)
	owned := &store.User{ID: "usr_owned", Username: "everyday", Role: store.RoleViewer, Status: "active", SSOProvider: "kysignon", SSOSubject: "daily-sub"}
	if err := st.Users().CreateUser(ctx, owned); err != nil {
		t.Fatal(err)
	}
	if err := st.Settings().SetSetting(ctx, store.InstallerUserKey(issuer, "daily-sub"), `{}`); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Unix()
	send := func(p KySignOnSyncPayload) {
		t.Helper()
		at++
		p.ID, p.Timestamp = "daily-sub", at
		body, _ := json.Marshal(p)
		if err := k.HandleSyncWebhook(ctx, body, crypto.ComputeHMACSHA256(body, secret)); err != nil {
			t.Fatal(err)
		}
	}
	get := func() *store.User {
		u, err := st.Users().GetUserBySSO(ctx, "kysignon", "daily-sub")
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	send(KySignOnSyncPayload{Event: "user.updated", Username: "renamed", Role: "admin", Status: "active"})
	if u := get(); u.Role != store.RoleViewer || u.Username != "everyday" {
		t.Fatalf("legacy delivery changed an installer-owned identity: %+v", u)
	}
	send(KySignOnSyncPayload{Event: "user.deleted"})
	if u := get(); u.Status != "inactive" {
		t.Fatalf("legacy deletion did not end access: %q", u.Status)
	}
	send(KySignOnSyncPayload{Event: "user.updated", Username: "everyday", Role: "viewer", Status: "active"})
	if u := get(); u.Status != "inactive" {
		t.Fatal("legacy delivery reactivated an installer-owned identity")
	}
}

// Two deliveries for one subject in the same second: a deactivation wins in either order, and
// two that keep access apply in arrival order.
func TestSameSecondDeactivationWins(t *testing.T) {
	for _, deactivateFirst := range []bool{true, false} {
		st, err := store.Open(context.Background(), testdb.Config(t))
		if err != nil {
			t.Fatal(err)
		}
		const secret = "webhook-secret-999"
		k := NewKySignOnClient(config.SSOConfig{KySignOnHMACSecret: secret}, st)
		send := func(p KySignOnSyncPayload) {
			t.Helper()
			body, _ := json.Marshal(p)
			if err := k.HandleSyncWebhook(context.Background(), body, crypto.ComputeHMACSHA256(body, secret)); err != nil {
				t.Fatal(err)
			}
		}
		now := time.Now().Unix()
		created := KySignOnSyncPayload{Event: "user.created", ID: "ext-same", Username: "ann", Role: "viewer", Status: "active", Timestamp: now - 1}
		send(created)
		deactivated := KySignOnSyncPayload{Event: "user.deactivated", ID: "ext-same", Timestamp: now}
		renamed := KySignOnSyncPayload{Event: "user.updated", ID: "ext-same", Username: "ann", DisplayName: "Ann", Role: "viewer", Status: "active", Timestamp: now}
		if deactivateFirst {
			send(deactivated)
			send(renamed) // acknowledged, changes nothing
		} else {
			send(renamed)
			send(deactivated)
		}
		u, err := st.Users().GetUserBySSO(context.Background(), "kysignon", "ext-same")
		if err != nil {
			t.Fatal(err)
		}
		if u.Status != "inactive" {
			t.Fatalf("deactivate first %v: a same-second delivery undid the deactivation", deactivateFirst)
		}
		if !deactivateFirst && u.DisplayName != "Ann" {
			t.Fatal("the earlier same-second update was not applied")
		}
		_ = st.Close()
	}
}

// A repeat of a delivery while it is still being applied is busy, so the sender retries it;
// once applied, a repeat is acknowledged and not applied again.
func TestRepeatDuringAndAfterApply(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const secret = "webhook-secret-999"
	k := NewKySignOnClient(config.SSOConfig{KySignOnHMACSecret: secret}, st)
	body, _ := json.Marshal(KySignOnSyncPayload{Event: "user.created", ID: "ext-repeat", Username: "bea", Role: "admin", Status: "active", Timestamp: time.Now().Unix()})
	sig := crypto.ComputeHMACSHA256(body, secret)

	entered, release := make(chan struct{}), make(chan struct{})
	var held atomic.Bool
	k.beforeApply = func() {
		if held.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
	}
	first := make(chan error, 1)
	go func() { first <- k.HandleSyncWebhook(ctx, body, sig) }()
	<-entered
	if err := k.HandleSyncWebhook(ctx, body, sig); !errors.Is(err, ErrSyncBusy) {
		t.Fatalf("a repeat during the apply: %v, want busy", err)
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}

	u, err := st.Users().GetUserBySSO(ctx, "kysignon", "ext-repeat")
	if err != nil {
		t.Fatal(err)
	}
	u.DisplayName = "changed since"
	if err := st.Users().UpdateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	if err := k.HandleSyncWebhook(ctx, body, sig); err != nil {
		t.Fatalf("a repeat after the apply: %v, want acknowledged", err)
	}
	if u, _ := st.Users().GetUserBySSO(ctx, "kysignon", "ext-repeat"); u.DisplayName != "changed since" {
		t.Fatal("a repeat after the apply was applied again")
	}
}
