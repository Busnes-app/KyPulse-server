package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Busnes-app/ky-primitives/logging"
	"github.com/Busnes-app/kypulse-server/internal/api"
	"github.com/Busnes-app/kypulse-server/internal/config"
	"github.com/Busnes-app/kypulse-server/internal/store"
)

// lookupFailingStore answers session or user lookups with err once armed, after letting the
// first skip session reads through (so a check inside an admitted request can be failed).
type lookupFailingStore struct {
	store.Store
	armed atomic.Bool
	user  bool // fail the user read instead of the session read
	del   bool // fail only session deletes
	skip  int32
	reads atomic.Int32
	err   error
}

func (s *lookupFailingStore) Sessions() store.SessionStore {
	return lookupFailingSessions{SessionStore: s.Store.Sessions(), owner: s}
}

func (s *lookupFailingStore) Users() store.UserStore {
	return lookupFailingUsers{UserStore: s.Store.Users(), owner: s}
}

type lookupFailingSessions struct {
	store.SessionStore
	owner *lookupFailingStore
}

func (s lookupFailingSessions) GetSession(ctx context.Context, tokenHash string) (*store.Session, error) {
	if s.owner.armed.Load() && !s.owner.user && !s.owner.del && s.owner.reads.Add(1) > s.owner.skip {
		return nil, s.owner.err
	}
	return s.SessionStore.GetSession(ctx, tokenHash)
}

func (s lookupFailingSessions) DeleteSession(ctx context.Context, tokenHash string) error {
	if s.owner.armed.Load() && s.owner.del {
		return s.owner.err
	}
	return s.SessionStore.DeleteSession(ctx, tokenHash)
}

func (s lookupFailingSessions) DeleteSessions(ctx context.Context, tokenHashes ...string) error {
	if s.owner.armed.Load() && s.owner.del {
		return s.owner.err
	}
	return s.SessionStore.DeleteSessions(ctx, tokenHashes...)
}

type lookupFailingUsers struct {
	store.UserStore
	owner *lookupFailingStore
}

func (s lookupFailingUsers) GetUserByID(ctx context.Context, id string) (*store.User, error) {
	if s.owner.armed.Load() && s.owner.user && !s.owner.del {
		return nil, s.owner.err
	}
	return s.UserStore.GetUserByID(ctx, id)
}

func serverOn(t *testing.T, cfg *config.Config, st store.Store) *api.Server {
	t.Helper()
	lg, err := logging.New(logging.Config{App: "kypulse", Out: io.Discard})
	if err != nil {
		t.Fatalf("logger: %v", err)
	}
	return api.NewServer(cfg, st, lg, newTestMonitor(t, cfg, st, lg), newTestKyYard(t, cfg, st, lg, nil))
}

func wantUnavailable(t *testing.T, label string, w *httptest.ResponseRecorder, body string) {
	t.Helper()
	resp := w.Result()
	var got map[string]string
	if err := json.Unmarshal([]byte(body), &got); err != nil || got["code"] != "unavailable" || resp.Header.Get("Retry-After") == "" {
		t.Errorf("%s: unavailable reply %q (Retry-After %q)", label, body, resp.Header.Get("Retry-After"))
	}
	if strings.Contains(body, "private connection details") {
		t.Errorf("%s: reply exposes the store error: %s", label, body)
	}
}

// A session lookup the store cannot answer is never read as signed out: every authenticated
// route answers 503 without running its handler, and /api/auth/me does not say
// authenticated:false. A missing or expired session still reads as signed out.
func TestFailedSessionLookupIsUnavailableNotSignedOut(t *testing.T) {
	t.Parallel()
	outage := errors.New("database dial failed: private connection details")
	routes := []struct{ method, path string }{
		{"GET", "/api/auth/me"},
		{"GET", "/api/settings"},
		{"GET", "/api/status"},        // requireSession
		{"GET", "/api/backup/status"}, // requireAdmin
		{"GET", "/api/log-sources"},   // requireAdmin, audited refusal
		{"PUT", "/api/backup/schedule"},
		{"POST", "/api/auth/change-password"},
	}
	for _, tc := range []struct {
		name string
		user bool
		err  error
		want int // for the authenticated routes; /me and settings are 200 when signed out
	}{
		{"session read fails", false, outage, http.StatusServiceUnavailable},
		{"user read fails", true, outage, http.StatusServiceUnavailable},
		{"session missing", false, store.ErrNotFound, http.StatusUnauthorized},
		{"session expired", false, store.ErrSessionExpired, http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, st, cfg := setupTestServer(t)
			session := loginAs(t, srv, st, "lookup-admin", "admin")
			wrapped := &lookupFailingStore{Store: st, user: tc.user, err: tc.err}
			srv = serverOn(t, cfg, wrapped)
			wrapped.armed.Store(true)
			for _, r := range routes {
				w := adminDo(t, srv, session, r.method, r.path, map[string]any{"interval_sec": 3600, "current_password": "x", "new_password": "y"})
				body := w.Body.String()
				want := tc.want
				if want == http.StatusUnauthorized && (r.path == "/api/auth/me" || r.path == "/api/settings") {
					want = http.StatusOK
				}
				if w.Code != want {
					t.Errorf("%s %s: %d %s, want %d", r.method, r.path, w.Code, body, want)
					continue
				}
				if want == http.StatusServiceUnavailable {
					wantUnavailable(t, r.method+" "+r.path, w, body)
				}
				if r.path == "/api/auth/me" && want == http.StatusOK && !strings.Contains(body, `"authenticated":false`) {
					t.Errorf("signed-out /me: %s", body)
				}
			}
			wrapped.armed.Store(false)
			if w := do(t, srv, "GET", "/api/backup/status", session); tc.err == outage && w.Code != http.StatusOK {
				t.Errorf("session lost after the outage: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

// The step-up check before a source pairing reads the session again; a failed read there is
// 503 too, never a 401 that would end the admin's session in the browser.
func TestFailedStepUpLookupIsUnavailable(t *testing.T) {
	t.Parallel()
	srv, st, cfg := setupTestServer(t)
	session := loginAs(t, srv, st, "stepup-admin", "admin")
	// requireAdmin reads the session twice (before and after the user); the step-up's read fails.
	wrapped := &lookupFailingStore{Store: st, skip: 2, err: errors.New("database dial failed: private connection details")}
	srv = serverOn(t, cfg, wrapped)
	wrapped.armed.Store(true)
	w := adminDo(t, srv, session, "POST", "/api/log-sources/pairing", map[string]any{"target_id": "t1", "password": "SuperSecretPass123!"})
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("step-up lookup failure: %d %s, want 503", w.Code, w.Body.String())
	}
	wantUnavailable(t, "pairing step-up", w, w.Body.String())
}

// Sign-out whose session delete fails is not a sign-out: the token would keep working wherever it
// was copied. It answers 503 and leaves the cookies, and a retry after the outage ends the session.
func TestFailedSignOutKeepsTheSessionAndItsCookies(t *testing.T) {
	t.Parallel()
	srv, st, cfg := setupTestServer(t)
	session := loginAs(t, srv, st, "logout-admin", "admin")
	wrapped := &lookupFailingStore{Store: st, del: true, err: errors.New("database dial failed: private connection details")}
	srv = serverOn(t, cfg, wrapped)
	wrapped.armed.Store(true)
	w := adminDo(t, srv, session, "POST", "/api/auth/logout", nil)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("logout with a failing delete: %d %s, want 503", w.Code, w.Body.String())
	}
	wantUnavailable(t, "logout", w, w.Body.String())
	if cookies := w.Result().Cookies(); len(cookies) != 0 {
		t.Fatalf("a failed sign-out touched the cookies: %v", cookies)
	}
	wrapped.armed.Store(false)
	if w := do(t, srv, "GET", "/api/auth/me", session); !strings.Contains(w.Body.String(), `"authenticated":true`) {
		t.Fatalf("the session should still be live after a failed sign-out: %s", w.Body.String())
	}
	if w := adminDo(t, srv, session, "POST", "/api/auth/logout", nil); w.Code != http.StatusOK || len(w.Result().Cookies()) == 0 {
		t.Fatalf("retried sign-out: %d %v", w.Code, w.Result().Cookies())
	}
	if w := do(t, srv, "GET", "/api/auth/me", session); !strings.Contains(w.Body.String(), `"authenticated":false`) {
		t.Fatalf("the session outlived a successful sign-out: %s", w.Body.String())
	}
}

// A disabled or deleted account is a definite answer, not an outage: the usual signed-out reply.
func TestDisabledOrDeletedUserIsSignedOut(t *testing.T) {
	t.Parallel()
	for _, gone := range []string{"disabled", "deleted"} {
		t.Run(gone, func(t *testing.T) {
			srv, st, _ := setupTestServer(t)
			session := loginAs(t, srv, st, "gone-"+gone, "admin")
			ctx := context.Background()
			u, err := st.Users().GetUserByUsername(ctx, "gone-"+gone)
			if err != nil {
				t.Fatal(err)
			}
			if gone == "deleted" {
				err = st.Users().DeleteUser(ctx, u.ID)
			} else {
				u.Status = "disabled"
				err = st.Users().UpdateUser(ctx, u)
			}
			if err != nil {
				t.Fatal(err)
			}
			if w := do(t, srv, "GET", "/api/backup/status", session); w.Code != http.StatusUnauthorized {
				t.Errorf("admin route: %d %s, want 401", w.Code, w.Body.String())
			}
			if w := do(t, srv, "GET", "/api/auth/me", session); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"authenticated":false`) {
				t.Errorf("/me: %d %s", w.Code, w.Body.String())
			}
		})
	}
}
