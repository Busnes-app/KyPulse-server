package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/logging"
	"github.com/Busnes-app/kypulse-server/internal/api"
	"github.com/Busnes-app/kypulse-server/internal/crypto"
	"github.com/Busnes-app/kypulse-server/internal/store"
)

// unreadBody is a request body of size bytes that records whether the handler read it.
type unreadBody struct {
	size int
	read bool
}

func (b *unreadBody) Read(p []byte) (int, error) {
	b.read = true
	if b.size <= 0 {
		return 0, io.EOF
	}
	n := min(len(p), b.size)
	clear(p[:n])
	b.size -= n
	return n, nil
}

// legacyDirectoryServer is a test server whose log lines go to the returned buffer.
func legacyDirectoryServer(t *testing.T) (*api.Server, store.Store, *bytes.Buffer) {
	t.Helper()
	srv, st, cfg := setupTestServer(t)
	cfg.SSO.KySignOnHMACSecret = "legacy-directory-secret-32-bytes"
	var buf bytes.Buffer
	lg, err := logging.New(logging.Config{App: "kypulse", Out: &buf})
	if err != nil {
		t.Fatal(err)
	}
	api.SetLoggerForTest(srv, lg)
	return srv, st, &buf
}

func postLegacy(srv *api.Server, header, value string, body io.Reader) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/api/sso/kysignon/sync", body)
	if header != "" {
		r.Header.Set(header, value)
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, r)
	return w
}

// The pre-release KySignOn directory format (hex HMAC of a flat body, no revision) is retired: a
// delivery in it is refused for good (410), with the fix in the answer, and changes nothing.
func TestLegacyDirectoryFormatIsRetired(t *testing.T) {
	t.Parallel()
	srv, st, _ := legacyDirectoryServer(t)
	ctx := context.Background()
	user := &store.User{ID: "u-legacy", Username: "ann", Role: store.RoleAdmin, Status: "active", SSOProvider: "kysignon", SSOSubject: "ext-legacy"}
	if err := st.Users().CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{"event": "user.deactivated", "id": "ext-legacy", "timestamp": time.Now().Unix()})
	for _, header := range []string{"X-KySignOn-Signature", "X-Signature-SHA256"} {
		w := postLegacy(srv, header, crypto.ComputeHMACSHA256(body, "legacy-directory-secret-32-bytes"), bytes.NewReader(body))
		var answer map[string]string
		if w.Code != http.StatusGone || json.Unmarshal(w.Body.Bytes(), &answer) != nil || answer["code"] != "directory_format_retired" || answer["error"] != "Update KyIdentity to 0.4.0 or later; this directory format is no longer accepted" {
			t.Fatalf("legacy delivery with %q: %d %s", header, w.Code, w.Body)
		}
	}
	if u, err := st.Users().GetUserBySSO(ctx, "kysignon", "ext-legacy"); err != nil || u.Status != "active" || u.Role != store.RoleAdmin {
		t.Fatalf("a refused legacy delivery changed the account: %+v %v", u, err)
	}
	if w := httptest.NewRecorder(); func() bool {
		srv.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/sso/kysignon/sync", nil))
		return w.Code != http.StatusMethodNotAllowed
	}() {
		t.Fatalf("GET on the directory route: %d", w.Code)
	}
}

// A missing or malformed signature is 401, as on the installer route, and logs nothing; the
// old format is 410. Neither reads the body, however large.
func TestLegacyDirectoryRouteRefusesWithoutReadingOrLogging(t *testing.T) {
	t.Parallel()
	srv, _, logged := legacyDirectoryServer(t)
	old := strings.Repeat("0123456789abcdef", 4)
	for _, c := range []struct {
		name, header, value string
		want                int
	}{
		{"missing", "", "", http.StatusUnauthorized},
		{"empty", "X-KySignOn-Signature", "", http.StatusUnauthorized},
		{"short hex", "X-KySignOn-Signature", old[:63], http.StatusUnauthorized},
		{"long hex", "X-KySignOn-Signature", old + "0", http.StatusUnauthorized},
		{"upper-case hex", "X-KySignOn-Signature", strings.ToUpper(old), http.StatusUnauthorized},
		{"prefixed hex", "X-Signature-SHA256", "sha256=" + old[:57], http.StatusUnauthorized},
		{"other version", "X-KySignOn-Signature", "v2=" + old, http.StatusUnauthorized},
		{"old format", "X-KySignOn-Signature", old, http.StatusGone},
		{"old format, other header", "X-Signature-SHA256", old, http.StatusGone},
	} {
		for _, size := range []int{64, 2 << 20} {
			body := &unreadBody{size: size}
			if w := postLegacy(srv, c.header, c.value, body); w.Code != c.want || body.read {
				t.Fatalf("%s, %d-byte body: %d (want %d), body read %v", c.name, size, w.Code, c.want, body.read)
			}
		}
	}
	if n := strings.Count(logged.String(), "directory_legacy_refused"); n != 1 {
		t.Fatalf("%d log lines for the refusals; want 1 (the first 410 only):\n%s", n, logged)
	}
}

// However many old-format deliveries arrive, one line an hour is logged, carrying only how many
// were refused since the previous line.
func TestLegacyDirectoryRefusalsLogOnceAnHour(t *testing.T) {
	t.Parallel()
	srv, _, logged := legacyDirectoryServer(t)
	old := strings.Repeat("fedcba9876543210", 4)
	for range 1000 {
		r := httptest.NewRequest(http.MethodPost, "/api/sso/kysignon/sync", strings.NewReader(`{"id":"attacker-chosen"}`))
		r.Header.Set("X-KySignOn-Signature", old)
		r.Header.Set("User-Agent", "attacker-agent")
		r.RemoteAddr = "203.0.113.9:4000"
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != http.StatusGone {
			t.Fatal(w.Code)
		}
	}
	lines := strings.Split(strings.TrimSpace(logged.String()), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], `"refused":1`) {
		t.Fatalf("a thousand refusals logged:\n%s", logged)
	}
	api.NoteLegacyDirectoryForTest(srv, time.Now().Add(time.Hour+time.Minute))
	lines = strings.Split(strings.TrimSpace(logged.String()), "\n")
	if len(lines) != 2 || !strings.Contains(lines[1], `"refused":1000`) {
		t.Fatalf("an hour later:\n%s", logged)
	}
	for _, leak := range []string{"attacker", "203.0.113", old} {
		if strings.Contains(logged.String(), leak) {
			t.Fatalf("the log line carries %q from a request:\n%s", leak, logged)
		}
	}
}
