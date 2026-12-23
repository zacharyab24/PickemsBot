/* admin_auth.go
 * Discord OAuth login, server-side sessions and CSRF checks for the admin pages.
 * Author: Zachary Bower
 */

package web

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"time"

	"pickems-bot/store"

	"github.com/jackc/pgx/v5"
)

const (
	sessionCookie     = "pickems_admin_session"
	stateCookie       = "pickems_oauth_state"
	stateCookieMaxAge = 10 * time.Minute
)

// newToken returns 256 bits of randomness, URL-safe.
func newToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// hashToken is what the database stores in place of the cookie value.
func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (s *Server) setCookie(w http.ResponseWriter, name, value string, maxAge time.Duration) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/admin",
		MaxAge:   int(maxAge.Seconds()),
		HttpOnly: true,
		Secure:   s.admin.secureCookies,
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) clearCookie(w http.ResponseWriter, name string) {
	s.setCookie(w, name, "", -time.Second)
}

// currentSession returns the unexpired session named by the request's cookie and its token hash.
func (s *Server) currentSession(r *http.Request) (store.AdminSession, string, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return store.AdminSession{}, "", false
	}
	hash := hashToken(c.Value)
	sess, err := s.api.Store.GetAdminSession(r.Context(), hash)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			s.logger().Error("failed to load admin session", "error", err)
		}
		return store.AdminSession{}, "", false
	}
	return sess, hash, true
}

// validCSRF checks the per-session token (header for htmx, form field for plain forms)
// and rejects requests the browser marks as cross-site.
func (s *Server) validCSRF(r *http.Request, sess store.AdminSession) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		return false
	}
	token := r.Header.Get("X-CSRF-Token")
	if token == "" {
		token = r.PostFormValue("csrf_token")
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(sess.CSRFToken)) == 1
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	state, err := newToken()
	if err != nil {
		s.logger().Error("failed to generate oauth state", "error", err)
		s.errorPage(w, r, http.StatusInternalServerError, "Something went wrong on our side. Try again in a moment.", "/admin/", "Back to servers")
		return
	}
	s.setCookie(w, stateCookie, state, stateCookieMaxAge)
	http.Redirect(w, r, s.admin.oauth.authorizeURL(state), http.StatusFound)
}

func (s *Server) handleCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	stateC, err := r.Cookie(stateCookie)
	s.clearCookie(w, stateCookie)
	got := r.URL.Query().Get("state")
	if err != nil || got == "" || subtle.ConstantTimeCompare([]byte(stateC.Value), []byte(got)) != 1 {
		s.errorPage(w, r, http.StatusBadRequest, "Your sign-in link was invalid or has expired.", "/admin/login", "Sign in again")
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		// The user declined the consent screen, or Discord returned an error.
		s.render(w, "login", "layout", adminView{Error: "Sign in was cancelled."})
		return
	}

	if !s.admin.callbacks.Allow() {
		s.logger().Warn("admin sign-in rate limited")
		s.errorPage(w, r, http.StatusTooManyRequests, "Too many sign-ins right now. Try again in a minute.", "/admin/login", "Sign in again")
		return
	}
	token, err := s.admin.oauth.exchangeCode(ctx, code)
	if err != nil {
		s.logger().Warn("oauth code exchange failed", "error", err)
		s.errorPage(w, r, http.StatusBadGateway, "Discord did not complete the sign-in. Try again.", "/admin/login", "Sign in again")
		return
	}
	defer s.admin.oauth.revoke(ctx, token)

	user, err := s.admin.oauth.fetchUser(ctx, token)
	if err != nil {
		s.logger().Warn("oauth user lookup failed", "error", err)
		s.errorPage(w, r, http.StatusBadGateway, "Discord did not complete the sign-in. Try again.", "/admin/login", "Sign in again")
		return
	}
	userGuilds, err := s.admin.oauth.fetchGuilds(ctx, token)
	if err != nil {
		s.logger().Warn("oauth guild lookup failed", "error", err)
		s.errorPage(w, r, http.StatusBadGateway, "Discord did not complete the sign-in. Try again.", "/admin/login", "Sign in again")
		return
	}
	botGuilds, err := s.admin.directory.BotGuilds(ctx)
	if err != nil {
		s.logger().Error("failed to list bot guilds", "error", err)
		s.errorPage(w, r, http.StatusBadGateway, "Discord did not complete the sign-in. Try again.", "/admin/login", "Sign in again")
		return
	}

	inBot := make(map[string]bool, len(botGuilds))
	for _, g := range botGuilds {
		inBot[g.ID] = true
	}
	var admin []store.AdminGuild
	for _, g := range userGuilds {
		if g.isAdmin() && inBot[g.ID] {
			admin = append(admin, store.AdminGuild{ID: g.ID, Name: g.Name})
		}
	}

	cookieToken, err := newToken()
	if err != nil {
		s.logger().Error("failed to generate session token", "error", err)
		s.errorPage(w, r, http.StatusInternalServerError, "Something went wrong on our side. Try again in a moment.", "/admin/", "Back to servers")
		return
	}
	csrf, err := newToken()
	if err != nil {
		s.logger().Error("failed to generate csrf token", "error", err)
		s.errorPage(w, r, http.StatusInternalServerError, "Something went wrong on our side. Try again in a moment.", "/admin/", "Back to servers")
		return
	}

	sess := store.AdminSession{
		UserID:    user.ID,
		Username:  user.Username,
		CSRFToken: csrf,
		Guilds:    admin,
		ExpiresAt: time.Now().Add(s.admin.sessionTTL),
	}
	if err := s.api.Store.CreateAdminSession(ctx, hashToken(cookieToken), sess); err != nil {
		s.logger().Error("failed to create admin session", "error", err)
		s.errorPage(w, r, http.StatusInternalServerError, "Something went wrong on our side. Try again in a moment.", "/admin/", "Back to servers")
		return
	}
	if err := s.api.Store.DeleteExpiredAdminSessions(ctx); err != nil {
		s.logger().Warn("failed to prune expired admin sessions", "error", err)
	}

	s.setCookie(w, sessionCookie, cookieToken, s.admin.sessionTTL)
	s.logger().Info("admin signed in", "user_id", user.ID, "guilds", len(admin))
	http.Redirect(w, r, "/admin/", http.StatusSeeOther)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	sess, hash, ok := s.currentSession(r)
	if ok {
		if !s.validCSRF(r, sess) {
			s.errorPage(w, r, http.StatusForbidden, "Your session is out of date. Go back and reload the page.", "/admin/", "Back to servers")
			return
		}
		if err := s.api.Store.DeleteAdminSession(r.Context(), hash); err != nil {
			s.logger().Error("failed to delete admin session", "error", err)
		}
	}
	s.clearCookie(w, sessionCookie)
	http.Redirect(w, r, "/admin/", http.StatusSeeOther)
}
