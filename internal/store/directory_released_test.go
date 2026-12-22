package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/applysetup"
	"github.com/Busnes-app/kypulse-server/internal/config"
	"github.com/Busnes-app/kypulse-server/internal/store"
	"github.com/Busnes-app/kypulse-server/internal/testdb"
)

// releasedApply is what versions up to 0.6.1 do with an installer-owned identity's delivery: one
// fence row by user ID, which knows no pairing.
func releasedApply(t *testing.T, st store.Store, userID string, u store.DirectoryUpdate) error {
	t.Helper()
	ctx := context.Background()
	type fence struct {
		Revision uint64 `json:"revision"`
		Digest   string `json:"digest"`
	}
	key := "installer.directory." + userID
	raw, err := st.Settings().GetSetting(ctx, key)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	if err == nil {
		var last fence
		if err := json.Unmarshal([]byte(raw), &last); err != nil {
			t.Fatal(err)
		}
		if u.Revision < last.Revision || u.Revision == last.Revision && u.Digest != last.Digest {
			return store.ErrDirectoryRefused
		}
		if u.Revision == last.Revision {
			return nil
		}
	}
	user, err := st.Users().GetUserByID(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	user.Status = "inactive"
	if u.Assigned {
		user.Status = "active"
	}
	if err := st.Users().UpdateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	next, _ := json.Marshal(fence{u.Revision, u.Digest})
	if err := st.Settings().SetSetting(ctx, key, string(next)); err != nil {
		t.Fatal(err)
	}
	return nil
}

// During an update a released version and this one apply deliveries for one database. Neither lets
// an older delivery undo what the other applied, and a connector paired again still starts at 1.
func TestDirectoryFenceIsSharedWithTheReleasedVersion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const issuer = "https://identity.test"
	setup := func(t *testing.T) (st store.Store, status func() string, deliver func(pairing string, revision uint64, assigned bool) error, released func(revision uint64, assigned bool) error, age func()) {
		t.Helper()
		cfg := testdb.Config(t)
		st, err := store.Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		b := applysetup.Common{Schema: applysetup.Schema, Service: "kypulse", SetupID: "271333e2-c221-4601-b249-563b3d828530", SSO: &applysetup.SSO{IssuerURL: issuer, ClientID: "pulse", ClientSecretFile: "/run/secrets/client", DirectorySecretFile: "/run/secrets/directory", RedirectURI: "https://pulse.test/api/sso/kysignon/callback"}, Everyday: []applysetup.Identity{{Issuer: issuer, Subject: "daily-sub", Username: "everyday"}}}
		if _, err := st.ApplyInstaller(ctx, config.InstallerBundle{Common: b}, false); err != nil {
			t.Fatal(err)
		}
		daily, err := st.Users().GetUserBySSO(ctx, "kysignon", "daily-sub")
		if err != nil {
			t.Fatal(err)
		}
		update := func(pairing string, revision uint64, assigned bool) store.DirectoryUpdate {
			u := store.DirectoryUpdate{Pairing: pairing, Issuer: issuer, Subject: "daily-sub", Event: "user.updated", Digest: strings.Repeat("a", 64), Revision: revision, Assigned: assigned}
			if !assigned {
				u.Event, u.Digest = "user.deactivated", strings.Repeat("b", 64)
			}
			return u
		}
		return st, func() string {
				u, err := st.Users().GetUserByID(ctx, daily.ID)
				if err != nil {
					t.Fatal(err)
				}
				return u.Status
			}, func(pairing string, revision uint64, assigned bool) error {
				return st.ApplyDirectory(ctx, update(pairing, revision, assigned))
			}, func(revision uint64, assigned bool) error {
				return releasedApply(t, st, daily.ID, update("", revision, assigned))
			}, func() {
				rawExec(t, cfg.Driver, cfg.DSN, `UPDATE server_settings SET updated_at = '2026-01-01 00:00:00+00:00' WHERE key = 'installer.directory.`+daily.ID+`'`)
			}
	}
	temporary := func(t *testing.T, err error) {
		t.Helper()
		if err == nil || errors.Is(err, store.ErrDirectoryRefused) {
			t.Fatalf("got %v, want a temporary error", err)
		}
	}
	ok := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	t.Run("this version applied last", func(t *testing.T) {
		_, status, deliver, released, _ := setup(t)
		ok(t, deliver("one", 10, false))
		if err := released(8, true); !errors.Is(err, store.ErrDirectoryRefused) || status() != "inactive" {
			t.Fatalf("the released version applied an older assignment: %v, %s", err, status())
		}
		ok(t, released(10, false)) // a retry
		ok(t, released(11, true))
		if status() != "active" {
			t.Fatal("the released version refused a newer delivery")
		}
	})
	t.Run("the released version applied last", func(t *testing.T) {
		_, status, deliver, released, _ := setup(t)
		ok(t, deliver("one", 5, true))
		ok(t, released(10, false))
		temporary(t, deliver("one", 8, true))
		temporary(t, deliver("one", 10, true))
		if err := deliver("one", 4, true); !errors.Is(err, store.ErrDirectoryRefused) {
			t.Fatalf("a delivery this version knows is old: %v", err)
		}
		ok(t, deliver("one", 10, false)) // a retry
		if status() != "inactive" {
			t.Fatal("an older assignment undid the removal")
		}
		ok(t, deliver("one", 11, true))
		if err := released(9, false); !errors.Is(err, store.ErrDirectoryRefused) || status() != "active" {
			t.Fatalf("the released version applied an older removal: %v, %s", err, status())
		}
	})
	t.Run("paired again", func(t *testing.T) {
		_, status, deliver, released, _ := setup(t)
		ok(t, deliver("one", 40, true))
		ok(t, deliver("two", 1, false))
		if status() != "inactive" {
			t.Fatal("the first removal of the new pairing")
		}
		ok(t, released(2, true)) // the row started again with the new pairing
		ok(t, deliver("two", 3, false))
		if status() != "inactive" {
			t.Fatal("the new pairing's next removal")
		}
	})
	t.Run("paired again after the released version", func(t *testing.T) {
		_, status, deliver, released, age := setup(t)
		ok(t, released(40, true))
		temporary(t, deliver("two", 1, false)) // just now: it may be older than what was applied
		age()
		ok(t, deliver("two", 1, false))
		if status() != "inactive" {
			t.Fatal("the first removal of the new pairing")
		}
		if err := released(1, true); !errors.Is(err, store.ErrDirectoryRefused) {
			t.Fatalf("the row did not start again: %v", err)
		}
	})
}

// Whatever order a sign-in's grant and a delivery that names no admin commit in, the person ends
// up a viewer, also when the delivery finds them one already.
func TestDirectoryWithdrawalRacesTheGrant(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	begun := time.Now().UTC().Add(-time.Second)
	for i := range 20 {
		sub := "sub-" + string(rune('a'+i))
		u := ssoUser("usr_"+sub, sub, sub)
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		withdrawn := removal(sub, 1)
		withdrawn.Event, withdrawn.Assigned, withdrawn.RolesSent = "user.updated", true, true
		var wg sync.WaitGroup
		wg.Add(2)
		var granted, applied error
		go func() {
			defer wg.Done()
			granted = st.Users().ChangeRole(ctx, u.ID, store.RoleViewer, store.RoleAdmin, begun)
		}()
		go func() {
			defer wg.Done()
			for range 10 { // a serialization failure is the 503 KyIdentity retries
				if applied = st.ApplyDirectory(ctx, withdrawn); applied == nil {
					return
				}
			}
		}()
		wg.Wait()
		if applied != nil || granted != nil && !errors.Is(granted, store.ErrRoleWithdrawn) {
			t.Fatalf("round %d: %v %v", i, granted, applied)
		}
		if u, err := st.Users().GetUserByID(ctx, u.ID); err != nil || u.Role != store.RoleViewer {
			t.Fatalf("round %d: %+v %v (grant: %v)", i, u, err, granted)
		}
	}
}
