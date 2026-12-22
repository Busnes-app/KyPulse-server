package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/Busnes-app/ky-primitives/password"
	"github.com/Busnes-app/kypulse-server/internal/auth"
	"github.com/Busnes-app/kypulse-server/internal/store"
)

// handleChangePassword replaces a local account's password, whether the change is required
// (first sign-in, operator reset) or the owner's own choice. All sessions are revoked
// atomically with the password update; the user signs in again afterward.
func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	user, _, err := s.sessions.AuthenticateRequest(r)
	if err != nil {
		s.writeAuthError(w, err)
		return
	}
	if user.SSOProvider != "local" {
		s.writeError(w, http.StatusConflict, "This account signs in through an identity provider; change the password there")
		return
	}
	if !s.allowAttempt("password-change:"+s.limitIP(r), 10, time.Minute) || !s.allowAccount("password-change-user:"+user.ID, 5, time.Minute) {
		s.writeError(w, http.StatusTooManyRequests, "Too many password change attempts")
		return
	}
	if !isJSON(r) {
		s.writeError(w, http.StatusUnsupportedMediaType, "Expected application/json")
		return
	}
	var req struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	if len(req.CurrentPassword) > 1024 || len(req.NewPassword) > 1024 {
		s.writeError(w, http.StatusBadRequest, "Password is too long")
		return
	}
	if err := auth.ValidatePassword(req.NewPassword); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.CurrentPassword == req.NewPassword {
		s.writeError(w, http.StatusBadRequest, "Choose a different password")
		return
	}
	key := stepUpKey(s, r, user.ID)
	if !s.loginOpen(key, 5) {
		s.writeError(w, http.StatusTooManyRequests, "Too many wrong passwords; wait a few minutes")
		return
	}
	ok, err := password.Verify(req.CurrentPassword, user.PasswordHash)
	if err != nil || !ok {
		s.spendLogin(key, 15*time.Minute)
		s.writeError(w, http.StatusUnauthorized, "Current password is incorrect")
		return
	}
	hash, err := password.Hash(req.NewPassword)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to secure password")
		return
	}
	if err := s.store.Users().CompletePasswordChange(r.Context(), user.ID, user.PasswordHash, hash, s.requestIP(r)); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.writeError(w, http.StatusConflict, "Account changed; sign in again")
			return
		}
		s.writeError(w, http.StatusInternalServerError, "Failed to change password")
		return
	}
	// The password transaction already ended every session, this one included; only the cookies remain.
	s.sessions.ClearCookies(w)
	s.writeJSON(w, http.StatusOK, map[string]bool{"password_changed": true, "login_required": true})
}
