package sso

import (
	"context"

	"github.com/Busnes-app/kypulse-server/internal/config"
	"golang.org/x/oauth2"
)

// KySignOnClient manages interactions with the central KySignOn identity provider.
// Directory deliveries are not its concern: KyIdentity's syncauth v1 suite directory is the
// API's installer directory route.
type KySignOnClient struct {
	flow *oauthFlow
}

func NewKySignOnClient(cfg config.SSOConfig) *KySignOnClient {
	return &KySignOnClient{flow: newOAuthFlow(cfg.KySignOnIssuer, cfg.KySignOnClientID, cfg.KySignOnSecret)}
}

// BuildAuthURL generates the authorization code URL with PKCE for KySignOn.
func (k *KySignOnClient) BuildAuthURL(ctx context.Context, redirectURI, state, verifier, nonce string) (string, error) {
	return k.flow.authCodeURL(ctx, redirectURI, state, verifier, nonce)
}

// BuildStepUpAuthURL is BuildAuthURL asking KyIdentity to check the user's credentials
// again (max_age=0, prompt=login), so the ID token's auth_time proves presence.
func (k *KySignOnClient) BuildStepUpAuthURL(ctx context.Context, redirectURI, state, verifier, nonce string) (string, error) {
	return k.flow.authCodeURL(ctx, redirectURI, state, verifier, nonce, oauth2.SetAuthURLParam("max_age", "0"), oauth2.SetAuthURLParam("prompt", "login"))
}

// ExchangeCode exchanges the authorization code and verifier for identity claims.
func (k *KySignOnClient) ExchangeCode(ctx context.Context, code, verifier, redirectURI, expectedNonce string) (*IdentityClaims, error) {
	claims, err := k.flow.exchange(ctx, code, verifier, redirectURI, expectedNonce)
	if err != nil {
		return nil, err
	}
	claims.Provider = "kysignon"
	return claims, nil
}

// VerifyLogoutToken verifies a back-channel logout token signed by KySignOn for this client.
func (k *KySignOnClient) VerifyLogoutToken(ctx context.Context, raw string) (*LogoutClaims, error) {
	return k.flow.verifyLogout(ctx, raw)
}
