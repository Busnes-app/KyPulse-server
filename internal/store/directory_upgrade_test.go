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

// releasedApply is what earlier versions do with an installer-owned identity's delivery: one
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

// An update stops every older instance and starts this version, which takes over what they recorded:
// a delivery older than the last one they applied stays refused, however long ago that was, and a
// connector paired again after that still starts at 1. An older instance that was left running is
// noticed instead of believed.
func TestDirectoryFenceOfAnEarlierVersionIsAdopted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const issuer = "https://identity.test"
	type install struct {
		st, second store.Store // two instances on one database
		status     func() string
		deliver    func(pairing string, revision uint64, assigned bool) error
		released   func(revision uint64, assigned bool) error
		row        func() string // the earlier version's fence, "" for none
	}
	setup := func(t *testing.T) install {
		t.Helper()
		cfg := testdb.Config(t)
		open := func() store.Store {
			st, err := store.Open(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			return st
		}
		st := open()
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
		return install{st, open(), func() string {
			u, err := st.Users().GetUserByID(ctx, daily.ID)
			if err != nil {
				t.Fatal(err)
			}
			return u.Status
		}, func(pairing string, revision uint64, assigned bool) error {
			return st.ApplyDirectory(ctx, update(pairing, revision, assigned))
		}, func(revision uint64, assigned bool) error {
			err := releasedApply(t, st, daily.ID, update("", revision, assigned))
			// However long ago it was written, the row counts.
			rawExec(t, cfg.Driver, cfg.DSN, `UPDATE server_settings SET updated_at = '2026-01-01 00:00:00+00:00' WHERE key = 'installer.directory.`+daily.ID+`'`)
			return err
		}, func() string {
			raw, err := st.Settings().GetSetting(ctx, "installer.directory."+daily.ID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				t.Fatal(err)
			}
			return raw
		}}
	}
	ok := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	refused := func(t *testing.T, in install, err error, status string) {
		t.Helper()
		if !errors.Is(err, store.ErrDirectoryRefused) || in.status() != status {
			t.Fatalf("an older delivery: %v, %s, want it refused and %s", err, in.status(), status)
		}
	}

	t.Run("taken over once", func(t *testing.T) {
		in := setup(t)
		ok(t, in.released(10, false))
		for range 2 { // the first start and a later one
			ok(t, in.st.AdoptDirectoryFences(ctx, "one"))
			if in.row() != "" {
				t.Fatal("the earlier version's row is left")
			}
			refused(t, in, in.deliver("one", 8, true), "inactive")
			refused(t, in, in.deliver("one", 10, true), "inactive")
			ok(t, in.deliver("one", 10, false)) // a retry
		}
		ok(t, in.deliver("one", 11, true))
		ok(t, in.deliver("two", 1, false)) // paired again
		if in.status() != "inactive" {
			t.Fatal("the first removal of a new pairing")
		}
	})
	t.Run("two instances start together", func(t *testing.T) {
		in := setup(t)
		ok(t, in.released(10, false))
		errs := make(chan error, 2)
		for _, st := range []store.Store{in.st, in.second} {
			go func() { errs <- st.AdoptDirectoryFences(ctx, "one") }()
		}
		ok(t, <-errs)
		ok(t, <-errs)
		if in.row() != "" {
			t.Fatal("the earlier version's row is left")
		}
		refused(t, in, in.deliver("one", 8, true), "inactive")
		ok(t, in.deliver("one", 11, true))
	})
	t.Run("an older instance left running", func(t *testing.T) {
		in := setup(t)
		ok(t, in.st.AdoptDirectoryFences(ctx, "one"))
		ok(t, in.deliver("one", 10, false))
		ok(t, in.released(8, true)) // nothing stops it; that is why it must be stopped first
		for _, assigned := range []bool{true, false} {
			if err := in.deliver("one", 11, assigned); !errors.Is(err, store.ErrOlderVersionRunning) || in.status() != "active" {
				t.Fatalf("a delivery beside an older version: %v, %s", err, in.status())
			}
		}
		// Stopped, and this one restarted: its own fence was ahead and stays.
		ok(t, in.st.AdoptDirectoryFences(ctx, "one"))
		refused(t, in, in.deliver("one", 9, true), "active")
		ok(t, in.deliver("one", 11, false))
		if in.status() != "inactive" {
			t.Fatal("the removal after the restart")
		}
	})
	// The older instance keeps the secret it started with, so what it writes belongs to the pairing
	// of the first start: also when this version was paired again in between, and also when that
	// first start found nothing to take over.
	for _, before := range []string{"with", "without"} {
		for _, now := range []string{"one", "two"} {
			t.Run("an older instance left running, first start "+before+" an old row, now paired as "+now, func(t *testing.T) {
				in := setup(t)
				if before == "with" {
					ok(t, in.released(5, true))
				}
				ok(t, in.st.AdoptDirectoryFences(ctx, "one"))
				removal := uint64(41)
				if now == "two" {
					removal = 2 // a new pairing starts at 1
					ok(t, in.st.AdoptDirectoryFences(ctx, now))
					ok(t, in.deliver(now, 1, true))
				}
				ok(t, in.released(40, true))
				if err := in.deliver(now, removal, false); !errors.Is(err, store.ErrOlderVersionRunning) || in.status() != "active" {
					t.Fatalf("the removal beside an older version: %v, %s", err, in.status())
				}
				for range 2 { // stopped, and this one restarted
					ok(t, in.st.AdoptDirectoryFences(ctx, now))
				}
				if in.row() != "" {
					t.Fatal("the earlier version's row is left")
				}
				ok(t, in.deliver(now, removal, false))
				if in.status() != "inactive" {
					t.Fatal("the repeated removal")
				}
				// The row is the floor of the pairing it came from, whichever is in effect.
				refused(t, in, in.deliver("one", 39, true), "inactive")
			})
		}
	}
}

// A sign-in and a delivery are dated by the database alone. Here its clock is three minutes behind
// this process's, as when this replica's and KyIdentity's clocks are both fast: a start taken from
// such a clock lies in the future and is refused, and one from the database orders with the delivery.
func TestSignInsAndDeliveriesUseTheDatabaseClock(t *testing.T) {
	defer store.SetDatabaseClockForTest(-3 * time.Minute)()
	ctx := context.Background()
	st := newTestStore(t)
	now := func() time.Time {
		t.Helper()
		at, err := st.Now(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return at
	}
	if d := time.Since(now()); d < 170*time.Second || d > 190*time.Second {
		t.Fatalf("the store's clock is %s behind, want the database's three minutes", d)
	}
	ann := ssoUser("usr_ann", "ann", "ann")
	if err := st.Users().CreateSSOUser(ctx, ann, now()); err != nil {
		t.Fatal(err)
	}
	session := func(token string, begun time.Time) error {
		return st.Sessions().CreateSession(ctx, &store.Session{TokenHash: token, UserID: ann.ID, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour), Begun: &begun}, ann.Credentials())
	}
	before := now()
	for i, u := range []store.DirectoryUpdate{removal("ann", 1), removal("ann", 2)} {
		if i == 1 {
			u.Event, u.Assigned, u.RolesSent = "user.updated", true, true
		}
		if err := st.ApplyDirectory(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	after, fast := now(), time.Now()
	for name, tc := range map[string]struct {
		begun         time.Time
		role, session error
	}{
		"begun before":         {before, store.ErrRoleWithdrawn, store.ErrSSOSessionEnded},
		"dated by this server": {fast, store.ErrLoginExpired, store.ErrLoginExpired},
		"begun after":          {after, nil, nil},
	} {
		if err := st.Users().ChangeRole(ctx, ann.ID, store.RoleViewer, store.RoleAdmin, tc.begun); !errors.Is(err, tc.role) {
			t.Fatalf("%s: role: %v, want %v", name, err, tc.role)
		} else if err == nil {
			if err := st.Users().ChangeRole(ctx, ann.ID, store.RoleAdmin, store.RoleViewer, tc.begun); err != nil {
				t.Fatal(err)
			}
		}
		if err := session(name, tc.begun); !errors.Is(err, tc.session) {
			t.Fatalf("%s: session: %v, want %v", name, err, tc.session)
		}
	}
	if err := st.Users().CreateSSOUser(ctx, ssoUser("usr_bob", "bob", "bob"), fast); !errors.Is(err, store.ErrLoginExpired) {
		t.Fatalf("an account for a start in the future: %v", err)
	}
}

// Every grant checks the sign-in's age itself, however long the callback was held before it.
func TestExpiredSignInIsGrantedNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	ann := ssoUser("usr_ann", "ann", "ann")
	if err := st.Users().CreateUser(ctx, ann); err != nil {
		t.Fatal(err)
	}
	now, err := st.Now(ctx)
	if err != nil {
		t.Fatal(err)
	}
	old := now.Add(-5 * time.Minute)
	for name, err := range map[string]error{
		"account": st.Users().CreateSSOUser(ctx, ssoUser("usr_bob", "bob", "bob"), old),
		"role":    st.Users().ChangeRole(ctx, ann.ID, store.RoleViewer, store.RoleAdmin, old),
		"session": st.Sessions().CreateSession(ctx, &store.Session{TokenHash: "s", UserID: ann.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour), Begun: &old}, ann.Credentials()),
	} {
		if !errors.Is(err, store.ErrLoginExpired) {
			t.Fatalf("%s for a sign-in older than its window: %v", name, err)
		}
	}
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
