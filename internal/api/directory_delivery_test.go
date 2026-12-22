package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kypulse-server/internal/crypto"
	"github.com/Busnes-app/kypulse-server/internal/kypost"
	"github.com/Busnes-app/kypulse-server/internal/sso"
	"github.com/Busnes-app/kypulse-server/internal/store"
	"github.com/Busnes-app/kypulse-server/internal/testdb"
)

// A directory delivery the store cannot apply answers 503 with Retry-After and a fixed text,
// never the store's error, so the sender retries rather than taking it for a bad signature;
// the retry applies the whole change. A bad signature stays 401.
func TestDirectoryDeliveryStoreFailureIsUnavailableThenRetried(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const secret = "directory-webhook-secret-for-tests"
	cfg := newTestConfig(t, false)
	cfg.SSO.KySignOnHMACSecret = secret
	srv, st, _ := setupTestServerWithConfig(t, cfg, nil, nil, &kypost.Link{})
	post := func(p sso.KySignOnSyncPayload, sig string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(p)
		if sig == "" {
			sig = crypto.ComputeHMACSHA256(body, secret)
		}
		r := httptest.NewRequest(http.MethodPost, "/api/sso/kysignon/sync", bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Signature-SHA256", sig)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		return w
	}
	now := time.Now().Unix()
	created := sso.KySignOnSyncPayload{Event: "user.created", ID: "ext-503", Username: "cara", Role: "viewer", Status: "active", Timestamp: now - 1}
	if w := post(created, ""); w.Code != http.StatusOK {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if w := post(sso.KySignOnSyncPayload{Event: "user.updated", ID: "ext-503", Timestamp: now}, "sha256=forged"); w.Code != http.StatusUnauthorized {
		t.Fatalf("a forged delivery: %d", w.Code)
	}
	u, err := st.Users().GetUserBySSO(ctx, "kysignon", "ext-503")
	if err != nil {
		t.Fatal(err)
	}
	old := &store.Session{TokenHash: "old-session", UserID: u.ID, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().Add(time.Hour).UTC()}
	if err := st.Sessions().CreateSession(ctx, old, u.Credentials()); err != nil {
		t.Fatal(err)
	}

	promoted := created
	promoted.Event, promoted.Role, promoted.Timestamp = "user.updated", "admin", now
	allow := testdb.RefuseSessionDeletes(t, cfg.Database)
	w := post(promoted, "")
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "5" {
		t.Fatalf("a store failure: %d %q %s", w.Code, w.Header().Get("Retry-After"), w.Body)
	}
	var answer map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil || answer["code"] != "unavailable" || len(answer) != 2 || strings.Contains(w.Body.String(), "refused") {
		t.Fatalf("the 503 must carry only the fixed text: %s", w.Body)
	}
	if u, _ := st.Users().GetUserBySSO(ctx, "kysignon", "ext-503"); u.Role != store.RoleViewer {
		t.Fatalf("the failed delivery saved role %q", u.Role)
	}

	allow()
	if w := post(promoted, ""); w.Code != http.StatusOK {
		t.Fatalf("retry: %d %s", w.Code, w.Body)
	}
	if u, _ := st.Users().GetUserBySSO(ctx, "kysignon", "ext-503"); u.Role != store.RoleAdmin {
		t.Fatalf("the retry saved role %q", u.Role)
	}
	if _, err := st.Sessions().GetSession(ctx, old.TokenHash); err == nil {
		t.Fatal("the old session survived the role change")
	}
}
