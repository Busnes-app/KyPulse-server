package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Busnes-app/kypulse-server/internal/crypto"
	"github.com/Busnes-app/kypulse-server/internal/store"
)

// The pre-release KySignOn directory format (hex HMAC of a flat body, no revision) is retired: a
// delivery in it is refused for good (410), with the fix in the answer, and changes nothing.
func TestLegacyDirectoryFormatIsRetired(t *testing.T) {
	t.Parallel()
	srv, st, cfg := setupTestServer(t)
	ctx := context.Background()
	cfg.SSO.KySignOnHMACSecret = "legacy-directory-secret-32-bytes"
	user := &store.User{ID: "u-legacy", Username: "ann", Role: store.RoleAdmin, Status: "active", SSOProvider: "kysignon", SSOSubject: "ext-legacy"}
	if err := st.Users().CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{"event": "user.deactivated", "id": "ext-legacy", "timestamp": time.Now().Unix()})
	for _, header := range []string{"X-KySignOn-Signature", "X-Signature-SHA256", ""} {
		r := httptest.NewRequest(http.MethodPost, "/api/sso/kysignon/sync", bytes.NewReader(body))
		if header != "" {
			r.Header.Set(header, crypto.ComputeHMACSHA256(body, cfg.SSO.KySignOnHMACSecret))
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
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
