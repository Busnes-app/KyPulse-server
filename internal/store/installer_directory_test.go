package store_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/applysetup"
	"github.com/Busnes-app/kypulse-server/internal/config"
	"github.com/Busnes-app/kypulse-server/internal/store"
)

// A row count the driver could not read is not a refusal: the delivery is answered as temporary
// (the sender keeps it and retries), nothing it would have written is kept, and the same delivery
// then applies. A refusal would make KyIdentity drop the change, which may be a deactivation.
func TestDirectoryUnreadRowCountIsTemporary(t *testing.T) {
	// Not parallel: it replaces a package hook.
	ctx := context.Background()
	st := newTestStore(t)
	issuer := "https://identity.test"
	b := applysetup.Common{Schema: applysetup.Schema, Service: "kypulse", SetupID: "271333e2-c221-4601-b249-563b3d828530", SSO: &applysetup.SSO{IssuerURL: issuer, ClientID: "pulse", ClientSecretFile: "/run/secrets/client", DirectorySecretFile: "/run/secrets/directory", RedirectURI: "https://pulse.test/api/sso/kysignon/callback"}, Everyday: []applysetup.Identity{{Issuer: issuer, Subject: "daily-sub", Username: "everyday"}}}
	if _, err := st.ApplyInstaller(ctx, config.InstallerBundle{Common: b}, false); err != nil {
		t.Fatal(err)
	}
	daily, err := st.Users().GetUserBySSO(ctx, "kysignon", "daily-sub")
	if err != nil {
		t.Fatal(err)
	}
	session := &store.Session{TokenHash: "daily-session", UserID: daily.ID, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour)}
	if err = st.Sessions().CreateSession(ctx, session, daily.Credentials()); err != nil {
		t.Fatal(err)
	}
	_, auditBefore, err := st.Audit().ListAuditRecords(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	update := store.DirectoryUpdate{Pairing: "pairing-1", Issuer: issuer, Subject: "daily-sub", Event: "user.deactivated", Digest: strings.Repeat("a", 64), Revision: 1}

	unread := errors.New("row count unavailable")
	restore := store.SetDirectoryRowsAffectedForTest(func(sql.Result) (int64, error) { return 0, unread })
	err = st.ApplyDirectory(ctx, update)
	restore()
	if !errors.Is(err, unread) || errors.Is(err, store.ErrDirectoryRefused) {
		t.Fatalf("an unread row count answered %v; want the read error, not a refusal", err)
	}
	if u, err := st.Users().GetUserBySSO(ctx, "kysignon", "daily-sub"); err != nil || u.Status != "active" {
		t.Fatalf("the failed delivery changed the account: %+v %v", u, err)
	}
	if _, err := st.Sessions().GetSession(ctx, session.TokenHash); err != nil {
		t.Fatalf("the failed delivery ended the session: %v", err)
	}
	settings, err := st.Settings().GetAllSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for k := range settings {
		if strings.HasPrefix(k, "installer.directory.") {
			t.Fatalf("the failed delivery kept its revision: %s", k)
		}
	}
	if _, after, err := st.Audit().ListAuditRecords(ctx, 0, 100); err != nil || after != auditBefore {
		t.Fatalf("the failed delivery wrote audit: %d -> %d %v", auditBefore, after, err)
	}

	if err = st.ApplyDirectory(ctx, update); err != nil {
		t.Fatalf("the retried delivery: %v", err)
	}
	if u, err := st.Users().GetUserBySSO(ctx, "kysignon", "daily-sub"); err != nil || u.Status != "inactive" {
		t.Fatalf("the retried deactivation: %+v %v", u, err)
	}
	if _, err := st.Sessions().GetSession(ctx, session.TokenHash); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the retried deactivation left the session: %v", err)
	}
}
