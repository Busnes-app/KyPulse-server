package api_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/logging"
	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/kypulse-server/internal/api"
	"github.com/Busnes-app/kypulse-server/internal/config"
	"github.com/Busnes-app/kypulse-server/internal/store"
)

const directorySecret = "directory-fixture-secret-32bytes"

// offboardingServer signs people in through a fake KyIdentity, creating accounts, and returns a
// sender of its directory deliveries. roles is the JSON of the body's roles, "" to leave it out.
func offboardingServer(t *testing.T) (*api.Server, store.Store, *fakeIdP, func(event, sub string, rev int, active bool, roles string) int) {
	t.Helper()
	srv, st, idp, _ := pairedServer(t)
	return srv, st, idp, func(event, sub string, rev int, active bool, roles string) int {
		t.Helper()
		return deliverAs(t, srv, directorySecret, event, sub, rev, active, roles)
	}
}

func pairedServer(t *testing.T) (*api.Server, store.Store, *fakeIdP, *config.Config) {
	t.Helper()
	idp := newFakeIdP(t)
	t.Setenv("KYPULSE_KYSIGNON_ISSUER", idp.URL)
	t.Setenv("KYPULSE_KYSIGNON_CLIENT_ID", "pulse")
	t.Setenv("KYPULSE_KYSIGNON_HMAC_SECRET", directorySecret)
	t.Setenv("KYPULSE_SSO_AUTO_PROVISION", "true")
	srv, st, cfg := setupTestServerFromEnv(t)
	return srv, st, idp, cfg
}

func deliverAs(t *testing.T, srv *api.Server, secret, event, sub string, rev int, active bool, roles string) int {
	t.Helper()
	if roles != "" {
		roles = `,"roles":` + roles
	}
	body := []byte(fmt.Sprintf(`{"id":%q,"active":%t%s,"meta":{"version":"W/\"%d\""}}`, sub, active, roles, rev))
	h, err := syncauth.Sign([]byte(secret), time.Now(), event, fmt.Sprintf("evt-%s-%d", sub, rev), body)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/installer/directory", bytes.NewReader(body))
	h.Apply(r)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, r)
	return w.Code
}

const (
	pulseAdmin = `[{"value":"kypulse.admin"}]`
	noRoles    = `[]`
)

// An account a sign-in created follows the directory: a removal ends its access at once, a
// return restores it, and losing admin applies at once. Admin itself is only given by a sign-in.
func TestDirectoryOffboardsSignInAccounts(t *testing.T) {
	srv, st, idp, deliver := offboardingServer(t)
	ctx := context.Background()
	account := func() *store.User {
		t.Helper()
		u, err := st.Users().GetUserBySSO(ctx, "kysignon", "alice")
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	apply := func(event string, rev int, active bool, roles string, want int) {
		t.Helper()
		if code := deliver(event, "alice", rev, active, roles); code != want {
			t.Fatalf("%s revision %d: %d, want %d", event, rev, code, want)
		}
	}
	idp.role = "admin"
	session := sessionCookie(t, ssoLogin(srv, idp, "alice", "sid-1"))

	// The same state, and a body that names no roles, change nothing.
	apply("user.created", 1, true, pulseAdmin, 204)
	apply("user.updated", 2, true, "", 204)
	if u := account(); u.Role != store.RoleAdmin || u.Status != "active" || !signedIn(srv, session) {
		t.Fatalf("an unchanged delivery changed the account: %s %s", u.Role, u.Status)
	}

	apply("user.updated", 3, true, noRoles, 204)
	if u := account(); u.Role != store.RoleViewer || u.Status != "active" || signedIn(srv, session) {
		t.Fatalf("admin loss not applied at once: %s %s", u.Role, u.Status)
	}
	idp.role = "viewer"
	session = sessionCookie(t, ssoLogin(srv, idp, "alice", "sid-2"))
	apply("user.updated", 4, true, pulseAdmin, 204)
	if u := account(); u.Role != store.RoleViewer || !signedIn(srv, session) {
		t.Fatalf("a delivery granted admin: %s", u.Role)
	}
	idp.role = "admin"
	session = sessionCookie(t, ssoLogin(srv, idp, "alice", "sid-3"))
	if account().Role != store.RoleAdmin {
		t.Fatal("the next sign-in did not grant admin")
	}

	for i, event := range []string{"user.updated", "user.deactivated", "user.deleted"} {
		rev := 5 + 2*i
		apply(event, rev, false, noRoles, 204)
		if u := account(); u.Status != "inactive" || signedIn(srv, session) {
			t.Fatalf("%s left access: %s", event, u.Status)
		}
		if w := ssoLogin(srv, idp, "alice", fmt.Sprintf("sid-off-%d", i)); w.Code != http.StatusForbidden {
			t.Fatalf("sign-in after %s: %d", event, w.Code)
		}
		apply(event, rev, false, noRoles, 204)         // a retry
		apply("user.updated", rev-1, true, "", 422)    // a stale return
		apply("user.updated", rev, true, noRoles, 422) // another body at the same revision
		if account().Status != "inactive" {
			t.Fatal("a refused delivery restored access")
		}
		apply("user.updated", rev+1, true, pulseAdmin, 204)
		session = sessionCookie(t, ssoLogin(srv, idp, "alice", fmt.Sprintf("sid-on-%d", i)))
		if !signedIn(srv, session) {
			t.Fatalf("no sign-in after the return from %s", event)
		}
	}
	if _, err := st.Audit().VerifyChain(ctx); err != nil {
		t.Fatal(err)
	}
}

// A person KyPulse has never seen: both answers are 204, since a sign-in would create them. The
// removal also stops a login KyIdentity issued before it, and its revision is remembered.
func TestDirectoryRemovalWithoutAnAccount(t *testing.T) {
	srv, st, idp, deliver := offboardingServer(t)
	if code := deliver("user.created", "bob", 1, true, noRoles); code != 204 {
		t.Fatal("assigned person who has not signed in", code)
	}
	if code := deliver("user.updated", "bob", 2, false, noRoles); code != 204 {
		t.Fatal("removal of a person who never signed in", code)
	}
	if w := ssoLogin(srv, idp, "bob", "sid-1"); w.Code != http.StatusUnauthorized {
		t.Fatal("a login from before the removal", w.Code)
	}
	if code := deliver("user.updated", "carol", 7, true, noRoles); code != 204 {
		t.Fatal(code)
	}
	carol := sessionCookie(t, ssoLogin(srv, idp, "carol", "sid-2"))
	if code := deliver("user.deleted", "carol", 6, false, noRoles); code != 422 || !signedIn(srv, carol) {
		t.Fatal("an older removal ended a newer account's session", code)
	}
	settings, err := st.Settings().GetAllSettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for k := range settings {
		if strings.Contains(k, "directory") && !strings.HasPrefix(k, "installer.") {
			t.Fatalf("directory state %q is not hidden from the settings route", k)
		}
	}
}

// A connector paired again signs with a new secret and starts at revision 1. Its first removal
// applies whatever revision the old pairing reached, and nothing the old one still sends does.
func TestDirectoryPairingStartsItsOwnRevisions(t *testing.T) {
	srv, st, idp, cfg := pairedServer(t)
	restartWith := func(secret string) {
		t.Helper()
		next := *cfg
		next.SSO.KySignOnHMACSecret = secret
		lg, err := logging.New(logging.Config{App: "kypulse", Out: io.Discard})
		if err != nil {
			t.Fatal(err)
		}
		srv = api.NewServer(&next, st, lg, newTestMonitor(t, &next, st, lg), newTestKyYard(t, &next, st, lg, nil))
	}
	const repaired = "directory-repaired-secret-32byte"
	var session *http.Cookie
	check := func(step, secret, event string, rev int, active bool, want int, access bool) {
		t.Helper()
		if code := deliverAs(t, srv, secret, event, "alice", rev, active, noRoles); code != want {
			t.Fatalf("%s: %d, want %d", step, code, want)
		}
		u, err := st.Users().GetUserBySSO(context.Background(), "kysignon", "alice")
		if err != nil || (u.Status == "active") != access || signedIn(srv, session) && !access {
			t.Fatalf("%s: %+v %v, session %t, want access %t", step, u, err, signedIn(srv, session), access)
		}
	}
	session = sessionCookie(t, ssoLogin(srv, idp, "alice", "sid-1"))
	check("old pairing", directorySecret, "user.updated", 40, true, 204, true)

	restartWith(repaired)
	if !signedIn(srv, session) {
		t.Fatal("pairing again ended a session")
	}
	check("late removal of the old pairing", directorySecret, "user.deactivated", 41, false, 401, true)
	if !signedIn(srv, session) {
		t.Fatal("a late delivery of the old pairing ended a session")
	}
	check("first removal of the new pairing", repaired, "user.deactivated", 1, false, 204, false)
	if w := ssoLogin(srv, idp, "alice", "sid-2"); w.Code != http.StatusForbidden {
		t.Fatal("sign-in after the removal", w.Code)
	}
	check("late return of the old pairing", directorySecret, "user.updated", 42, true, 401, false)
	check("retry", repaired, "user.deactivated", 1, false, 204, false)
	check("another body at the same revision", repaired, "user.updated", 1, true, 422, false)
	check("return", repaired, "user.updated", 3, true, 204, true)
	check("stale removal of the new pairing", repaired, "user.deactivated", 2, false, 422, true)

	// Back to the old secret: its own revisions go on where they stopped.
	restartWith(directorySecret)
	check("stale revision of the old pairing", directorySecret, "user.deactivated", 39, false, 422, true)
	check("next revision of the old pairing", directorySecret, "user.deactivated", 41, false, 204, false)
}
