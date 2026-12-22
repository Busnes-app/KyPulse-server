package store_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/kypulse-server/internal/store"
)

func ssoUser(id, username, subject string) *store.User {
	return &store.User{ID: id, Username: username, Role: store.RoleViewer, Status: "active", SSOProvider: "kysignon", SSOSubject: subject}
}

func removal(subject string, revision uint64) store.DirectoryUpdate {
	return store.DirectoryUpdate{Issuer: "https://identity.test", Subject: subject, Event: "user.deactivated", Digest: strings.Repeat("b", 64), Revision: revision, Provisions: true}
}

func ssoSession(st store.Store, u *store.User, token string) error {
	now := time.Now().UTC()
	return st.Sessions().CreateSession(context.Background(), &store.Session{TokenHash: token, UserID: u.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}, u.Credentials())
}

// An older install can hold several accounts of one subject. A removal reaches all of them.
func TestDirectoryRemovalReachesEveryAccountOfTheSubject(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	users := []*store.User{ssoUser("usr_1", "alice", "sub"), ssoUser("usr_2", "alice.old", "")}
	for _, u := range append(users, ssoUser("usr_3", "bob", "other")) {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		if err := ssoSession(st, u, "session-"+u.ID); err != nil {
			t.Fatal(err)
		}
	}
	users[1].SSOSubject = "sub"
	if err := st.Users().UpdateUser(ctx, users[1]); err != nil {
		t.Fatal(err)
	}
	if err := st.Users().CreateUser(ctx, ssoUser("usr_4", "alice.new", "sub")); !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatalf("another account of the subject: %v", err)
	}
	if err := st.ApplyDirectory(ctx, removal("sub", 1)); err != nil {
		t.Fatal(err)
	}
	for _, u := range users {
		if got, err := st.Users().GetUserByID(ctx, u.ID); err != nil || got.Status != "inactive" {
			t.Fatalf("%s: %+v %v", u.ID, got, err)
		}
		if _, err := st.Sessions().GetSession(ctx, "session-"+u.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%s kept its session: %v", u.ID, err)
		}
	}
	if _, err := st.Sessions().GetSession(ctx, "session-usr_3"); err != nil {
		t.Fatalf("another person's session: %v", err)
	}
	records, _, err := st.Audit().ListAuditRecords(ctx, 0, 100)
	if err != nil || len(records) != 1 || records[0].Action != "sso.directory_applied" || records[0].Details != "user.deactivated accounts=usr_1,usr_2" {
		t.Fatalf("audit: %+v %v", records, err)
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
		go func() {
			defer wg.Done()
			if signIn = st.Users().CreateUser(ctx, u); signIn == nil {
				signIn = ssoSession(st, u, "session-"+sub)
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
