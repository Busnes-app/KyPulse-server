package store_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/kypulse-server/internal/store"
	"github.com/Busnes-app/kypulse-server/internal/testdb"
)

func ssoUser(id, username, subject string) *store.User {
	return &store.User{ID: id, Username: username, Role: store.RoleViewer, Status: "active", SSOProvider: "kysignon", SSOSubject: subject}
}

func removal(subject string, revision uint64) store.DirectoryUpdate {
	return store.DirectoryUpdate{Pairing: "pairing-1", Issuer: "https://identity.test", Subject: subject, Event: "user.deactivated", Digest: strings.Repeat("b", 64), Revision: revision, Provisions: true}
}

func ssoSession(st store.Store, u *store.User, token string, begun time.Time) error {
	now := time.Now().UTC()
	return st.Sessions().CreateSession(context.Background(), &store.Session{TokenHash: token, UserID: u.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour), Begun: &begun}, u.Credentials())
}

// Installs from before the unique index can hold several accounts of one subject. The first start
// settles them without deleting any, a removal then reaches the person, and no second account of a
// subject can appear again.
func TestDuplicateSubjectsAreSettledOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	open := func() store.Store {
		t.Helper()
		st, err := store.Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	st := open()
	all := []string{"usr_a1", "usr_a2", "usr_b1", "usr_b2", "usr_c1", "usr_c2", "usr_d1"}
	for i, id := range all {
		u := ssoUser(id, id, id)
		u.CreatedAt = time.Now().UTC().Add(time.Duration(i-10) * time.Hour)
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		if err := ssoSession(st, u, "session-"+id, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	// a: both active. b: the newer one was deactivated. c: the installer owns the newer one.
	if err := st.Settings().SetSetting(ctx, store.InstallerUserKey("https://identity.test", "sub-c"), `{"userId":"usr_c2"}`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	rawExec(t, cfg.Driver, cfg.DSN, `DROP INDEX idx_users_sso_subject`,
		`UPDATE users SET sso_subject = 'sub-a' WHERE id LIKE 'usr_a%'`,
		`UPDATE users SET sso_subject = 'sub-b' WHERE id LIKE 'usr_b%'`,
		`UPDATE users SET sso_subject = 'sub-c' WHERE id LIKE 'usr_c%'`,
		`UPDATE users SET status = 'inactive' WHERE id = 'usr_b2'`)

	settled := map[string]string{
		"usr_a1": "sub-a active", "usr_a2": " inactive",
		"usr_b1": "sub-b inactive", "usr_b2": " inactive",
		"usr_c1": " inactive", "usr_c2": "sub-c active",
		"usr_d1": "usr_d1 active",
	}
	for start := range 2 {
		st = open()
		for _, id := range all {
			u, err := st.Users().GetUserByID(ctx, id)
			if err != nil {
				t.Fatalf("start %d: %s: %v", start, id, err)
			}
			if got := u.SSOSubject + " " + u.Status; got != settled[id] || u.Username != id {
				t.Fatalf("start %d: %s is %q, want %q", start, id, got, settled[id])
			}
			_, err = st.Sessions().GetSession(ctx, "session-"+id)
			if active := u.Status == "active"; active != (err == nil) || !active && !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("start %d: %s (%s) session: %v", start, id, u.Status, err)
			}
		}
		records, _, err := st.Audit().ListAuditRecords(ctx, 0, 100)
		if err != nil || len(records) != 3 {
			t.Fatalf("start %d: audit %+v %v", start, records, err)
		}
		for _, r := range records {
			if r.Action != "sso.duplicate_settled" || !strings.HasPrefix(r.Details, "detached=usr_") {
				t.Fatalf("audit: %+v", r)
			}
		}
		if _, err := st.Audit().VerifyChain(ctx); err != nil {
			t.Fatal(err)
		}
		if start == 0 {
			st.Close()
		}
	}
	defer st.Close()

	if err := st.Users().CreateUser(ctx, ssoUser("usr_a3", "usr_a3", "sub-a")); !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatalf("a second account of a subject: %v", err)
	}
	detached, err := st.Users().GetUserByID(ctx, "usr_a2")
	if err != nil {
		t.Fatal(err)
	}
	detached.SSOSubject = "sub-a"
	if err := st.Users().UpdateUser(ctx, detached); !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatalf("the index let the subject back in: %v", err)
	}
	if err := st.ApplyDirectory(ctx, removal("", 1)); !errors.Is(err, store.ErrDirectoryRefused) {
		t.Fatalf("a delivery without a subject: %v", err)
	}
	if err := st.ApplyDirectory(ctx, removal("sub-a", 1)); err != nil {
		t.Fatal(err)
	}
	back := removal("sub-b", 1)
	back.Event, back.Assigned = "user.updated", true
	if err := st.ApplyDirectory(ctx, back); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"usr_a1": "inactive", "usr_a2": "inactive", "usr_b1": "active", "usr_b2": "inactive"} {
		if u, err := st.Users().GetUserByID(ctx, id); err != nil || u.Status != want {
			t.Fatalf("%s after the directory: %+v %v, want %s", id, u, err, want)
		}
	}
}

// First sign-ins of one person at once, under different names, create one account.
func TestConcurrentFirstSignInsCreateOneAccount(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	const n = 8
	results := make(chan error, n)
	for i := range n {
		name := "alice" + string(rune('a'+i))
		go func() { results <- st.Users().CreateUser(context.Background(), ssoUser("usr_"+name, name, "sub")) }()
	}
	created := 0
	for range n {
		if err := <-results; err == nil {
			created++
		} else if !errors.Is(err, store.ErrAlreadyExists) {
			t.Fatal(err)
		}
	}
	if created != 1 {
		t.Fatalf("%d accounts of one subject, want 1", created)
	}
}

// Whatever order a removal and a first sign-in commit in, no session survives the removal.
func TestDirectoryRemovalRacesFirstSignIn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	for i := range 20 {
		sub := "sub-" + string(rune('a'+i))
		u := ssoUser("usr_"+sub, sub, sub)
		var wg sync.WaitGroup
		wg.Add(2)
		var signIn, applied error
		begun := time.Now()
		go func() {
			defer wg.Done()
			if signIn = st.Users().CreateSSOUser(ctx, u, begun); signIn == nil {
				signIn = ssoSession(st, u, "session-"+sub, begun)
			}
		}()
		go func() {
			defer wg.Done()
			// A serialization failure is the 503 KyIdentity retries.
			for range 10 {
				if applied = st.ApplyDirectory(ctx, removal(sub, 1)); applied == nil {
					return
				}
			}
		}()
		wg.Wait()
		if applied != nil {
			t.Fatalf("removal: %v", applied)
		}
		if _, err := st.Sessions().GetSession(ctx, "session-"+sub); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("round %d: a session survived the removal: %v (sign-in: %v)", i, err, signIn)
		}
	}
}
