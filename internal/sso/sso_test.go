package sso_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/Busnes-app/kypulse-server/internal/config"
	"github.com/Busnes-app/kypulse-server/internal/sso"
	"github.com/coreos/go-oidc/v3/oidc"
)

func TestOAuthAuthorizationURLUsesDiscoveryAndPKCE(t *testing.T) {
	var issuer string
	idp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/openid-configuration" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": issuer, "authorization_endpoint": issuer + "/authorize",
			"token_endpoint": issuer + "/token", "jwks_uri": issuer + "/keys",
		})
	}))
	defer idp.Close()
	issuer = idp.URL

	client := sso.NewKySignOnClient(config.SSOConfig{KySignOnIssuer: issuer, KySignOnClientID: "client"})
	authURL, err := client.BuildAuthURL(oidc.ClientContext(context.Background(), idp.Client()), "https://app.example/callback", "state", "verifier", "nonce")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	if parsed.Path != "/authorize" || query.Get("state") != "state" || query.Get("nonce") != "nonce" || query.Get("code_challenge_method") != "S256" || query.Get("code_challenge") == "" {
		t.Fatalf("unexpected authorization URL: %s", authURL)
	}
}

func TestSAMLServiceProvider(t *testing.T) {
	sp := sso.NewSAMLServiceProvider("https://app.busnes.app/saml/metadata", "https://app.busnes.app/saml/acs")

	metadata := sp.GenerateMetadata()
	if len(metadata) == 0 || !testing.Verbose() && len(metadata) < 50 {
		if len(metadata) == 0 {
			t.Errorf("expected non-empty metadata")
		}
	}

}

func TestRoleForMapsUnknownRolesToViewer(t *testing.T) {
	cases := map[string]string{
		"admin":   "admin",
		"viewer":  "viewer",
		"user":    "viewer",
		"manager": "viewer",
		"":        "viewer",
		"Admin":   "viewer",
	}
	for claimed, want := range cases {
		if got := sso.RoleFor(claimed); got != want {
			t.Errorf("RoleFor(%q) = %q, want %q", claimed, got, want)
		}
	}
}

func TestLocalRolePrefersPerAppRoles(t *testing.T) {
	cases := []struct {
		claims sso.IdentityClaims
		want   string
		ok     bool
	}{
		{sso.IdentityClaims{Roles: []string{"admin"}}, "admin", true},
		{sso.IdentityClaims{Roles: []string{"kypulse.admin"}}, "admin", true},
		{sso.IdentityClaims{Roles: []string{"kycalendar.admin"}, Role: "admin"}, "viewer", true},
		{sso.IdentityClaims{Roles: []string{"user"}, Role: "admin"}, "viewer", true},
		{sso.IdentityClaims{Roles: []string{}, Role: "admin"}, "viewer", true},
		{sso.IdentityClaims{Role: "admin"}, "admin", true},
		{sso.IdentityClaims{Role: "user"}, "viewer", true},
		{sso.IdentityClaims{}, "", false},
	}
	for _, c := range cases {
		if got, ok := c.claims.LocalRole(); got != c.want || ok != c.ok {
			t.Errorf("LocalRole(%+v) = %q, %v; want %q, %v", c.claims, got, ok, c.want, c.ok)
		}
	}
}
