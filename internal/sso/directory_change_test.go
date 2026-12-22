package sso_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Busnes-app/kypulse-server/internal/config"
	"github.com/Busnes-app/kypulse-server/internal/crypto"
	"github.com/Busnes-app/kypulse-server/internal/sso"
	"github.com/Busnes-app/kypulse-server/internal/store"
	"github.com/Busnes-app/kypulse-server/internal/testdb"
)

// sessionDeleteFault makes the database refuse every session deletion until cleared, so the
// failure happens inside the store's own transaction.
type sessionDeleteFault struct {
	db       *sql.DB
	postgres bool
}

func newSessionDeleteFault(t *testing.T, cfg config.DatabaseConfig) *sessionDeleteFault {
	t.Helper()
	f := &sessionDeleteFault{postgres: cfg.Driver == "postgres"}
	driver := "sqlite"
	if f.postgres {
		driver = "pgx"
	}
	db, err := sql.Open(driver, cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	f.db = db
	return f
}

func (f *sessionDeleteFault) set(t *testing.T) {
	t.Helper()
	stmts := []string{`CREATE TRIGGER refuse_session_delete BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT, 'session delete refused'); END`}
	if f.postgres {
		stmts = []string{
			`CREATE OR REPLACE FUNCTION refuse_session_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'session delete refused'; END $$`,
			`CREATE TRIGGER refuse_session_delete BEFORE DELETE ON sessions FOR EACH ROW EXECUTE FUNCTION refuse_session_delete()`,
		}
	}
	for _, q := range stmts {
		if _, err := f.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

func (f *sessionDeleteFault) clear(t *testing.T) {
	t.Helper()
	q := `DROP TRIGGER refuse_session_delete`
	if f.postgres {
		q += ` ON sessions`
	}
	if _, err := f.db.Exec(q); err != nil {
		t.Fatal(err)
	}
}

func (f *sessionDeleteFault) order(t *testing.T, subject string) int64 {
	t.Helper()
	q := `SELECT latest FROM sso_sync_order WHERE provider = 'kysignon' AND subject = ?`
	if f.postgres {
		q = `SELECT latest FROM sso_sync_order WHERE provider = 'kysignon' AND subject = $1`
	}
	var latest int64
	if err := f.db.QueryRow(q, subject).Scan(&latest); err != nil {
		t.Fatal(err)
	}
	return latest
}

// A delivery whose session deletion fails saves nothing, neither the profile nor its order,
// and fails so the provider retries; the retry does the whole change, the old session is
// refused, and re-enabling the account does not bring it back.
func TestDirectoryChangeEndsSessionsInTheSameTransaction(t *testing.T) {
	cases := []struct {
		name   string
		change func(p sso.KySignOnSyncPayload) sso.KySignOnSyncPayload
		role   string
		status string
	}{
		{"role up", func(p sso.KySignOnSyncPayload) sso.KySignOnSyncPayload {
			p.Event, p.Role = "user.updated", "admin"
			return p
		}, store.RoleAdmin, "active"},
		{"deactivated", func(p sso.KySignOnSyncPayload) sso.KySignOnSyncPayload { p.Event = "user.deactivated"; return p }, store.RoleViewer, "inactive"},
		{"disabled by status", func(p sso.KySignOnSyncPayload) sso.KySignOnSyncPayload {
			p.Event, p.Status = "user.updated", "inactive"
			return p
		}, store.RoleViewer, "inactive"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := testdb.Config(t)
			st, err := store.Open(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			fault := newSessionDeleteFault(t, cfg)
			const secret = "webhook-secret-999"
			client := sso.NewKySignOnClient(config.SSOConfig{KySignOnHMACSecret: secret}, st)
			send := func(p sso.KySignOnSyncPayload) error {
				body, _ := json.Marshal(p)
				return client.HandleSyncWebhook(ctx, body, crypto.ComputeHMACSHA256(body, secret))
			}
			get := func() *store.User {
				u, err := st.Users().GetUserBySSO(ctx, "kysignon", "ext-atomic")
				if err != nil {
					t.Fatal(err)
				}
				return u
			}

			now := time.Now().Unix()
			created := sso.KySignOnSyncPayload{Event: "user.created", ID: "ext-atomic", Username: "ann", Email: "ann@example.test", Role: "viewer", Status: "active", Timestamp: now - 2}
			if err := send(created); err != nil {
				t.Fatal(err)
			}
			u := get()
			old := &store.Session{TokenHash: "old-session", UserID: u.ID, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().Add(time.Hour).UTC()}
			if err := st.Sessions().CreateSession(ctx, old, u.Credentials()); err != nil {
				t.Fatal(err)
			}

			change := tc.change(created)
			change.Timestamp = now - 1
			fault.set(t)
			if err := send(change); err == nil {
				t.Fatal("a delivery whose session deletion failed was acknowledged")
			}
			if u := get(); u.Role != store.RoleViewer || u.Status != "active" {
				t.Fatalf("a failed delivery saved the profile: %s/%s", u.Role, u.Status)
			}
			if got := fault.order(t, "ext-atomic"); got != created.Timestamp {
				t.Fatalf("a failed delivery saved its order: %d", got)
			}
			if _, err := st.Sessions().GetSession(ctx, old.TokenHash); err != nil {
				t.Fatalf("a failed delivery ended the session: %v", err)
			}

			fault.clear(t)
			if err := send(change); err != nil {
				t.Fatalf("retry: %v", err)
			}
			if u := get(); u.Role != tc.role || u.Status != tc.status {
				t.Fatalf("retry saved %s/%s, want %s/%s", u.Role, u.Status, tc.role, tc.status)
			}
			if _, err := st.Sessions().GetSession(ctx, old.TokenHash); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("old session after the retry: %v", err)
			}

			enabled := created
			enabled.Event, enabled.Timestamp = "user.updated", now
			if err := send(enabled); err != nil {
				t.Fatal(err)
			}
			if u := get(); u.Role != store.RoleViewer || u.Status != "active" {
				t.Fatalf("re-enable saved %s/%s", u.Role, u.Status)
			}
			if _, err := st.Sessions().GetSession(ctx, old.TokenHash); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("re-enabling revived the old session: %v", err)
			}
		})
	}
}

// A role change ends the user's sessions in either direction; a name or email change keeps them.
func TestDirectoryRoleChangeEndsSessionsNameChangeKeepsThem(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const secret = "webhook-secret-999"
	client := sso.NewKySignOnClient(config.SSOConfig{KySignOnHMACSecret: secret}, st)
	at := time.Now().Unix() - 10
	p := sso.KySignOnSyncPayload{Event: "user.created", ID: "ext-roles", Username: "bea", Email: "bea@example.test", Role: "admin", Status: "active"}
	send := func() {
		t.Helper()
		at++
		p.Timestamp = at
		body, _ := json.Marshal(p)
		if err := client.HandleSyncWebhook(ctx, body, crypto.ComputeHMACSHA256(body, secret)); err != nil {
			t.Fatal(err)
		}
	}
	send()
	n := 0
	signIn := func() string {
		t.Helper()
		u, err := st.Users().GetUserBySSO(ctx, "kysignon", "ext-roles")
		if err != nil {
			t.Fatal(err)
		}
		n++
		s := &store.Session{TokenHash: "session-" + string(rune('a'+n)), UserID: u.ID, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().Add(time.Hour).UTC()}
		if err := st.Sessions().CreateSession(ctx, s, u.Credentials()); err != nil {
			t.Fatal(err)
		}
		return s.TokenHash
	}
	live := func(hash string) bool {
		_, err := st.Sessions().GetSession(ctx, hash)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
		return err == nil
	}

	p.Event = "user.updated"
	s := signIn()
	p.Username, p.Email, p.DisplayName = "bea2", "bea2@example.test", "Bea"
	send()
	if !live(s) {
		t.Fatal("a name-only change ended the session")
	}
	p.Role = "viewer"
	send()
	if live(s) {
		t.Fatal("a role change down kept the session")
	}
	s = signIn()
	p.Role = "admin"
	send()
	if live(s) {
		t.Fatal("a role change up kept the session")
	}
}
