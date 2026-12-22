package store_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Busnes-app/kypulse-server/internal/store"
	"github.com/Busnes-app/kypulse-server/internal/testdb"
)

// A directory deletion locks the user row before its sessions, the order an administrator's
// role change (and a sign-in) takes, so the two at once on PostgreSQL wait for each other
// instead of deadlocking. The other transaction here holds the user row the way ChangeRole
// does, waits until the deletion is blocked, then deletes the sessions.
func TestDirectoryDeleteAndRoleChangeDoNotDeadlock(t *testing.T) {
	ctx := context.Background()
	cfg := testdb.Config(t)
	if cfg.Driver != "postgres" {
		t.Skip("row-lock order is a PostgreSQL property; SQLite serialises writers")
	}
	st, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	u := &store.User{ID: "usr_lock", Username: "lock", Role: store.RoleViewer, Status: "active", SSOProvider: "kysignon", SSOSubject: "lock-sub"}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	for j := 0; j < 3; j++ {
		s := &store.Session{TokenHash: fmt.Sprintf("lock-%d", j), UserID: u.ID, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().Add(time.Hour).UTC()}
		if err := st.Sessions().CreateSession(ctx, s, u.Credentials()); err != nil {
			t.Fatal(err)
		}
	}
	db, err := sql.Open("pgx", cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE users SET role = 'admin' WHERE id = $1`, u.ID); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	deleted := make(chan error, 1)
	go func() {
		_, err := st.Users().ApplyDirectoryChange(ctx, store.DirectoryChange{Provider: "kysignon", Subject: u.SSOSubject, At: now, Floor: now - 300, DeleteID: u.ID, Removal: true})
		deleted <- err
	}()
	for waiting := 0; waiting == 0; {
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE 'DELETE FROM %' AND datname = current_database()`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-deleted:
			t.Fatalf("the deletion finished while the user row was held: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = $1`, u.ID); err != nil {
		t.Fatalf("the role change's session deletion: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-deleted; err != nil {
		t.Fatalf("the deletion: %v", err)
	}
	if _, err := st.Users().GetUserByID(ctx, u.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the user was not deleted: %v", err)
	}
}
