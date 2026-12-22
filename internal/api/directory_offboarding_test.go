package api_test

import (
	"bytes"
	"context"
	"errors"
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
	"github.com/coreos/go-oidc/v3/oidc"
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
// removal stops every login, whenever it began, until KyIdentity assigns the person again; after
// that, one begun before the removal is still refused.
func TestDirectoryRemovalWithoutAnAccount(t *testing.T) {
	srv, st, idp, deliver := offboardingServer(t)
	if code := deliver("user.created", "bob", 1, true, noRoles); code != 204 {
		t.Fatal("assigned person who has not signed in", code)
	}
	if code := deliver("user.updated", "bob", 2, false, noRoles); code != 204 {
		t.Fatal("removal of a person who never signed in", code)
	}
	idp.sub, idp.sid, idp.iat = "bob", "sid-1", time.Now().Add(30*time.Second) // a clock ahead
	before := time.Now().Add(-time.Second)
	noAccount := func(when string, w *httptest.ResponseRecorder, want int) {
		t.Helper()
		if w.Code != want {
			t.Fatalf("%s: %d, want %d", when, w.Code, want)
		}
		if _, err := st.Users().GetUserBySSO(context.Background(), "kysignon", "bob"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%s created an account: %v", when, err)
		}
	}
	noAccount("a login from before the removal", ssoCallbackBegun(srv, idp.Client(), before), http.StatusForbidden)
	for range 2 {
		noAccount("a login begun after the removal", ssoLogin(srv, idp, "bob", "sid-1"), http.StatusForbidden)
	}
	if code := deliver("user.updated", "bob", 1, true, noRoles); code != 422 {
		t.Fatal("an assignment older than the removal", code)
	}
	noAccount("a login after an older assignment", ssoLogin(srv, idp, "bob", "sid-1"), http.StatusForbidden)
	// The connector is paired again: its assignment lifts what the earlier pairing removed.
	if err := st.ApplyDirectory(context.Background(), store.DirectoryUpdate{Pairing: "another", Issuer: "https://id.example", Subject: "bob", Event: "user.updated", Digest: strings.Repeat("a", 64), Revision: 1, Assigned: true, Provisions: true}); err != nil {
		t.Fatal(err)
	}
	idp.sub, idp.sid, idp.iat = "bob", "sid-1", time.Now().Add(30*time.Second)
	noAccount("a login from before the removal, assigned again", ssoCallbackBegun(srv, idp.Client(), before), http.StatusUnauthorized)
	if w := ssoLogin(srv, idp, "bob", "sid-1"); sessionCookie(t, w) == nil {
		t.Fatal("a login after the new assignment", w.Code)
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

// heldUsers runs before and after around the callback's account read, which follows the token
// exchange: whatever they deliver lands on a sign-in under way.
type heldUsers struct {
	store.UserStore
	before, after func()
}

func (h heldUsers) GetUserBySSO(ctx context.Context, provider, subject string) (*store.User, error) {
	h.before()
	u, err := h.UserStore.GetUserBySSO(ctx, provider, subject)
	h.after()
	return u, err
}

type heldStore struct {
	store.Store
	users heldUsers
}

func (h heldStore) Users() store.UserStore { return h.users }

// A sign-in that holds its token when a delivery takes the role or the access away does not bring
// it back, wherever the delivery lands between the exchange and the session, and whatever the
// provider's clock says.
func TestDirectoryOutranksASignInUnderWay(t *testing.T) {
	srv, st, idp, deliver := offboardingServer(t)
	ctx := context.Background()
	nothing := func() {}
	n := 0
	for _, tc := range []struct {
		name string
		// local is the account's role before; "" for none. signIn delivers what the hook does.
		local   string
		deliver func(t *testing.T, sub string)
		code    int
		role    string // afterwards; "" for no account
	}{
		{"viewer, admin withdrawn", store.RoleViewer, func(t *testing.T, sub string) {
			if code := deliver("user.updated", sub, 5, true, noRoles); code != 204 {
				t.Fatal(code)
			}
		}, http.StatusFound, store.RoleViewer},
		{"admin, admin withdrawn", store.RoleAdmin, func(t *testing.T, sub string) {
			if code := deliver("user.updated", sub, 5, true, noRoles); code != 204 {
				t.Fatal(code)
			}
		}, http.StatusFound, store.RoleViewer},
		{"no account, admin withdrawn", "", func(t *testing.T, sub string) {
			if code := deliver("user.updated", sub, 5, true, noRoles); code != 204 {
				t.Fatal(code)
			}
		}, http.StatusFound, store.RoleViewer},
		{"viewer, removed and assigned again", store.RoleViewer, func(t *testing.T, sub string) {
			if a, b := deliver("user.deactivated", sub, 5, false, noRoles), deliver("user.updated", sub, 6, true, pulseAdmin); a != 204 || b != 204 {
				t.Fatal(a, b)
			}
		}, http.StatusUnauthorized, store.RoleViewer},
		{"admin, removed and assigned again", store.RoleAdmin, func(t *testing.T, sub string) {
			if a, b := deliver("user.deactivated", sub, 5, false, ""), deliver("user.updated", sub, 6, true, pulseAdmin); a != 204 || b != 204 {
				t.Fatal(a, b)
			}
		}, http.StatusUnauthorized, store.RoleAdmin},
		{"no account, removed and assigned again", "", func(t *testing.T, sub string) {
			if a, b := deliver("user.deactivated", sub, 5, false, noRoles), deliver("user.updated", sub, 6, true, pulseAdmin); a != 204 || b != 204 {
				t.Fatal(a, b)
			}
		}, http.StatusUnauthorized, ""},
	} {
		for _, where := range []string{"before the read", "after the read"} {
			t.Run(tc.name+", "+where, func(t *testing.T) {
				n++
				sub := fmt.Sprintf("held-%d", n)
				if tc.local != "" {
					if err := st.Users().CreateUser(ctx, &store.User{ID: "usr_" + sub, Username: sub, Role: tc.local, Status: "active", SSOProvider: "kysignon", SSOSubject: sub}); err != nil {
						t.Fatal(err)
					}
				}
				hook := func() { api.SetStoreForTest(srv, st); tc.deliver(t, sub) }
				h := heldUsers{st.Users(), hook, nothing}
				if where == "after the read" {
					h.before, h.after = nothing, hook
				}
				api.SetStoreForTest(srv, heldStore{st, h})
				defer api.SetStoreForTest(srv, st)
				idp.role = "admin"
				w := ssoLoginAt(srv, idp, sub, "sid-"+sub, time.Now().Add(30*time.Second))
				if w.Code != tc.code || hasSession(w) != (tc.code == http.StatusFound) {
					t.Fatalf("the sign-in under way: %d %s", w.Code, w.Body)
				}
				u, err := st.Users().GetUserBySSO(ctx, "kysignon", sub)
				if tc.role == "" && !errors.Is(err, store.ErrNotFound) || tc.role != "" && (err != nil || u.Role != tc.role || u.Status != "active") {
					t.Fatalf("the account: %+v %v, want role %q", u, err, tc.role)
				}
				if tc.code == http.StatusFound && !signedIn(srv, sessionCookie(t, w)) {
					t.Fatal("the sign-in has no session")
				}
				// A sign-in begun afterwards gets what KyIdentity says.
				if w := ssoLogin(srv, idp, sub, "sid-later-"+sub); w.Code != http.StatusFound {
					t.Fatalf("a later sign-in: %d %s", w.Code, w.Body)
				}
				if u, err := st.Users().GetUserBySSO(ctx, "kysignon", sub); err != nil || u.Role != store.RoleAdmin {
					t.Fatalf("a later sign-in did not grant administrator: %+v %v", u, err)
				}
			})
		}
	}
}

// The browser holds the start of its sign-in, so a moved, unsigned or foreign one is refused.
func TestSSOLoginStartIsSigned(t *testing.T) {
	srv, st, idp, _ := offboardingServer(t)
	idp.sub, idp.sid = "alice", "sid-1"
	try := func(value string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/sso/kysignon/callback?code=c&state=s1", nil)
		req = req.WithContext(oidc.ClientContext(req.Context(), idp.Client()))
		req.AddCookie(&http.Cookie{Name: "ky_pkce_s1", Value: "verifier-verifier-verifier-verifier-verifier"})
		req.AddCookie(&http.Cookie{Name: "ky_nonce_s1", Value: value})
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}
	good := api.SSOLoginProofForTest(srv, "s1", "n1", time.Now())
	parts := strings.Split(good, ".")
	for name, value := range map[string]string{
		"moved":              parts[0] + "." + fmt.Sprint(time.Now().Add(time.Minute).UnixMicro()) + "." + parts[2],
		"unsigned":           "n1",
		"empty":              "",
		"of another sign-in": api.SSOLoginProofForTest(srv, "s2", "n1", time.Now()),
	} {
		if w := try(value); w.Code != http.StatusBadRequest || hasSession(w) {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if _, err := st.Users().GetUserBySSO(context.Background(), "kysignon", "alice"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("a refused sign-in created an account", err)
	}
	if w := try(good); !hasSession(w) {
		t.Fatalf("the unchanged sign-in: %d %s", w.Code, w.Body)
	}
}

// fixedClock is a database whose clock reads at.
type fixedClock struct {
	store.Store
	at time.Time
}

func (f fixedClock) Now(context.Context) (time.Time, error) { return f.at, nil }

// The start of a sign-in is the database's time, whatever this server's clock says.
func TestSSOLoginStartIsTheDatabaseTime(t *testing.T) {
	srv, st, idp, _ := offboardingServer(t)
	at := time.Now().Add(-3 * time.Minute).UTC().Truncate(time.Microsecond)
	api.SetStoreForTest(srv, fixedClock{st, at})
	defer api.SetStoreForTest(srv, st)
	req := httptest.NewRequest(http.MethodGet, "/api/sso/kysignon/login", nil)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req.WithContext(oidc.ClientContext(req.Context(), idp.Client())))
	for _, c := range w.Result().Cookies() {
		if strings.HasPrefix(c.Name, "ky_nonce_") {
			if parts := strings.Split(c.Value, "."); len(parts) != 3 || parts[1] != fmt.Sprint(at.UnixMicro()) {
				t.Fatalf("the start is %q, want %d", c.Value, at.UnixMicro())
			}
			return
		}
	}
	t.Fatalf("no nonce cookie: %d %s", w.Code, w.Body)
}

// A callback held after the token exchange until the sign-in is past its window grants nothing.
func TestSSOCallbackHeldPastTheWindow(t *testing.T) {
	srv, st, idp, _ := offboardingServer(t)
	ctx := context.Background()
	if err := st.Users().CreateUser(ctx, &store.User{ID: "usr_held", Username: "held", Role: store.RoleViewer, Status: "active", SSOProvider: "kysignon", SSOSubject: "held"}); err != nil {
		t.Fatal(err)
	}
	for sub, role := range map[string]string{"held": "admin", "held-viewer": "", "held-new": "admin"} {
		if sub == "held-viewer" {
			if err := st.Users().CreateUser(ctx, &store.User{ID: "usr_" + sub, Username: sub, Role: store.RoleViewer, Status: "active", SSOProvider: "kysignon", SSOSubject: sub}); err != nil {
				t.Fatal(err)
			}
		}
		hold := 300 * time.Millisecond
		begun := time.Now().Add(-5*time.Minute + hold - time.Millisecond)
		api.SetStoreForTest(srv, heldStore{st, heldUsers{st.Users(), func() { time.Sleep(hold) }, func() {}}})
		idp.sub, idp.sid, idp.iat, idp.role = sub, "sid-"+sub, time.Now(), role
		w := ssoCallbackBegun(srv, idp.Client(), begun)
		api.SetStoreForTest(srv, st)
		if w.Code != http.StatusUnauthorized || hasSession(w) {
			t.Fatalf("%s: %d %s", sub, w.Code, w.Body)
		}
		u, err := st.Users().GetUserBySSO(ctx, "kysignon", sub)
		if sub == "held-new" && !errors.Is(err, store.ErrNotFound) || sub != "held-new" && (err != nil || u.Role != store.RoleViewer) {
			t.Fatalf("%s: %+v %v", sub, u, err)
		}
	}
}
