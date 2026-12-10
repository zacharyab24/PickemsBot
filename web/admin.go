/* admin.go
 * Admin settings pages: server-rendered html/template with htmx for partial updates.
 * Every guild-scoped route re-checks, live against Discord, that the signed-in user
 * is an administrator of a guild the bot is in.
 * Author: Zachary Bower
 */

package web

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"net/url"
	"time"

	"pickems-bot/app"
	"pickems-bot/store"

	"github.com/jackc/pgx/v5/pgconn"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

const defaultSessionTTL = 2 * time.Hour

// GuildDirectory is the Discord-side lookups the admin page needs; the bot implements it.
type GuildDirectory interface {
	BotGuilds() ([]app.GuildRef, error)
	IsGuildAdmin(guildID, userID string) (bool, error)
	GuildChannels(guildID string) ([]app.ChannelInfo, error)
}

// AdminConfig enables the admin pages. A nil *AdminConfig leaves them disabled.
type AdminConfig struct {
	ClientID     string
	ClientSecret string
	RedirectURL  string // must end in /admin/callback and be registered in the Discord application
	Directory    GuildDirectory
	SessionTTL   time.Duration // defaults to 2 hours
}

type adminState struct {
	oauth         *oauthClient
	directory     GuildDirectory
	sessionTTL    time.Duration
	secureCookies bool
	pages         map[string]*template.Template
}

type configRow struct {
	ChannelID   string
	ChannelName string
	Tournament  string
	Round       string
}

// adminView is the template data shared by every admin page and partial.
type adminView struct {
	CSRF        string
	Username    string
	Guild       store.AdminGuild
	Guilds      []store.AdminGuild
	Rows        []configRow
	Channels    []app.ChannelInfo
	Tournaments []string
	Error       string
	Notice      string
}

func newAdminState(cfg *AdminConfig) (*adminState, error) {
	if cfg.ClientID == "" || cfg.ClientSecret == "" || cfg.Directory == nil {
		return nil, errors.New("admin: client id, client secret and a guild directory are required")
	}
	redirect, err := url.Parse(cfg.RedirectURL)
	if err != nil || (redirect.Scheme != "http" && redirect.Scheme != "https") || redirect.Host == "" {
		return nil, fmt.Errorf("admin: invalid redirect url %q", cfg.RedirectURL)
	}

	ttl := cfg.SessionTTL
	if ttl <= 0 {
		ttl = defaultSessionTTL
	}
	a := &adminState{
		oauth:         newOAuthClient(cfg.ClientID, cfg.ClientSecret, cfg.RedirectURL),
		directory:     cfg.Directory,
		sessionTTL:    ttl,
		secureCookies: redirect.Scheme == "https",
		pages:         make(map[string]*template.Template),
	}
	for _, name := range []string{"login", "index", "guild"} {
		t, err := template.ParseFS(templateFS, "templates/layout.html", "templates/partials.html", "templates/"+name+".html")
		if err != nil {
			return nil, fmt.Errorf("admin: parse %s template: %w", name, err)
		}
		a.pages[name] = t
	}
	return a, nil
}

// registerAdminRoutes mounts the admin pages and static assets on mux.
func (s *Server) registerAdminRoutes(mux *http.ServeMux, cfg *AdminConfig) error {
	a, err := newAdminState(cfg)
	if err != nil {
		return err
	}
	s.admin = a

	static, err := fs.Sub(staticFS, "static")
	if err != nil {
		return err
	}
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))

	mux.HandleFunc("GET /admin/{$}", s.secure(s.handleAdminIndex))
	mux.HandleFunc("GET /admin/login", s.secure(s.handleLogin))
	mux.HandleFunc("GET /admin/callback", s.secure(s.handleCallback))
	mux.HandleFunc("POST /admin/logout", s.secure(s.handleLogout))

	mux.HandleFunc("GET /admin/guilds/{guildID}", s.secure(s.guildRoute(s.handleGuildPage)))
	mux.HandleFunc("GET /admin/guilds/{guildID}/rounds", s.secure(s.guildRoute(s.handleRounds)))
	mux.HandleFunc("POST /admin/guilds/{guildID}/channels", s.secure(s.guildRoute(s.handleSaveChannel)))
	mux.HandleFunc("POST /admin/guilds/{guildID}/channels/{channelID}/remove", s.secure(s.guildRoute(s.handleRemoveChannel)))
	return nil
}

// secure adds the response headers every admin response carries.
func (s *Server) secure(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		hdr := w.Header()
		hdr.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'")
		hdr.Set("X-Content-Type-Options", "nosniff")
		hdr.Set("Referrer-Policy", "no-referrer")
		hdr.Set("Cache-Control", "no-store")
		h(w, r)
	}
}

// render executes the named template into a buffer first so a template error yields a clean 500.
func (s *Server) render(w http.ResponseWriter, page, name string, data any) {
	var buf bytes.Buffer
	if err := s.admin.pages[page].ExecuteTemplate(&buf, name, data); err != nil {
		s.logger().Error("failed to render admin template", "page", page, "template", name, "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) handleAdminIndex(w http.ResponseWriter, r *http.Request) {
	sess, _, ok := s.currentSession(r)
	if !ok {
		s.render(w, "login", "layout", adminView{})
		return
	}
	s.render(w, "index", "layout", adminView{CSRF: sess.CSRFToken, Username: sess.Username, Guilds: sess.Guilds})
}

// guildHandler serves a guild-scoped route once the caller is verified as an admin of that guild.
type guildHandler func(w http.ResponseWriter, r *http.Request, sess store.AdminSession, guild store.AdminGuild)

// guildRoute authenticates the session, verifies the CSRF token on writes, and
// confirms live against Discord that the user is still an administrator of a
// guild the bot is in. Anything else is a 404 so guild existence is not leaked.
func (s *Server) guildRoute(h guildHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, _, ok := s.currentSession(r)
		if !ok {
			s.unauthenticated(w, r)
			return
		}
		if r.Method != http.MethodGet && !s.validCSRF(r, sess) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}

		guildID := r.PathValue("guildID")
		var guild store.AdminGuild
		for _, g := range sess.Guilds {
			if g.ID == guildID {
				guild = g
				break
			}
		}
		if guild.ID == "" {
			http.NotFound(w, r)
			return
		}

		isAdmin, err := s.admin.directory.IsGuildAdmin(guildID, sess.UserID)
		if err != nil {
			s.logger().Warn("admin check against discord failed", "guild_id", guildID, "error", err)
		}
		if err != nil || !isAdmin {
			http.NotFound(w, r)
			return
		}
		h(w, r, sess, guild)
	}
}

// unauthenticated sends a browser to the login page, or tells htmx to do so.
func (s *Server) unauthenticated(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("HX-Request") == "true" {
		w.Header().Set("HX-Redirect", "/admin/")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	http.Redirect(w, r, "/admin/", http.StatusSeeOther)
}

func (s *Server) handleGuildPage(w http.ResponseWriter, r *http.Request, sess store.AdminSession, guild store.AdminGuild) {
	view, err := s.guildView(r.Context(), sess, guild)
	if err != nil {
		s.logger().Error("failed to load guild page", "guild_id", guild.ID, "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s.render(w, "guild", "layout", view)
}

// guildView loads everything the guild page and its configs partial display.
func (s *Server) guildView(ctx context.Context, sess store.AdminSession, guild store.AdminGuild) (adminView, error) {
	channels, err := s.admin.directory.GuildChannels(guild.ID)
	if err != nil {
		return adminView{}, err
	}
	cfgs, err := s.api.ListConfigs(ctx, guild.ID)
	if err != nil {
		return adminView{}, err
	}
	tournaments, err := s.api.ListTournamentNames(ctx)
	if err != nil {
		return adminView{}, err
	}

	names := make(map[string]string, len(channels))
	for _, c := range channels {
		names[c.ID] = c.Name
	}
	rows := make([]configRow, 0, len(cfgs))
	for _, c := range cfgs {
		if c.ResultsChannelID == nil {
			continue
		}
		row := configRow{ChannelID: *c.ResultsChannelID, ChannelName: *c.ResultsChannelID}
		if name, ok := names[row.ChannelID]; ok {
			row.ChannelName = name
		}
		if c.TournamentName != nil {
			row.Tournament = *c.TournamentName
		}
		if c.Round != nil {
			row.Round = *c.Round
		}
		rows = append(rows, row)
	}

	return adminView{
		CSRF:        sess.CSRFToken,
		Username:    sess.Username,
		Guild:       guild,
		Rows:        rows,
		Channels:    channels,
		Tournaments: tournaments,
	}, nil
}

// renderConfigs re-renders the channels partial with an optional message.
func (s *Server) renderConfigs(w http.ResponseWriter, r *http.Request, sess store.AdminSession, guild store.AdminGuild, notice, errMsg string) {
	view, err := s.guildView(r.Context(), sess, guild)
	if err != nil {
		s.logger().Error("failed to load guild configs", "guild_id", guild.ID, "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	view.Notice, view.Error = notice, errMsg
	s.render(w, "guild", "configs", view)
}

func (s *Server) handleRounds(w http.ResponseWriter, r *http.Request, _ store.AdminSession, _ store.AdminGuild) {
	rounds, err := s.api.ListRoundsForTournament(r.Context(), r.URL.Query().Get("tournament"))
	if err != nil {
		s.logger().Error("failed to list rounds", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s.render(w, "guild", "rounds", rounds)
}

func (s *Server) handleSaveChannel(w http.ResponseWriter, r *http.Request, sess store.AdminSession, guild store.AdminGuild) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	channelID, tournament, round := r.PostForm.Get("channel_id"), r.PostForm.Get("tournament"), r.PostForm.Get("round")
	if channelID == "" || tournament == "" || round == "" {
		s.renderConfigs(w, r, sess, guild, "", "Choose a channel, tournament and round.")
		return
	}

	channels, err := s.admin.directory.GuildChannels(guild.ID)
	if err != nil {
		s.logger().Error("failed to list guild channels", "guild_id", guild.ID, "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if !channelInList(channels, channelID) {
		s.renderConfigs(w, r, sess, guild, "", "That channel does not belong to this server.")
		return
	}

	if _, err := s.api.SetConfigTournament(r.Context(), guild.ID, channelID, tournament, round); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			s.renderConfigs(w, r, sess, guild, "", "That tournament is already tracked in another channel of this server.")
			return
		}
		s.logger().Warn("failed to save channel config", "guild_id", guild.ID, "channel_id", channelID, "error", err)
		s.renderConfigs(w, r, sess, guild, "", "Could not save: that tournament and round was not found.")
		return
	}
	s.logger().Info("admin page saved channel config", "guild_id", guild.ID, "channel_id", channelID, "user_id", sess.UserID)
	s.renderConfigs(w, r, sess, guild, "Saved.", "")
}

func (s *Server) handleRemoveChannel(w http.ResponseWriter, r *http.Request, sess store.AdminSession, guild store.AdminGuild) {
	channelID := r.PathValue("channelID")
	if err := s.api.RemoveConfig(r.Context(), guild.ID, channelID); err != nil {
		s.logger().Error("failed to remove channel config", "guild_id", guild.ID, "channel_id", channelID, "error", err)
		s.renderConfigs(w, r, sess, guild, "", "Could not remove that channel.")
		return
	}
	s.logger().Info("admin page removed channel config", "guild_id", guild.ID, "channel_id", channelID, "user_id", sess.UserID)
	s.renderConfigs(w, r, sess, guild, "Removed.", "")
}

func channelInList(channels []app.ChannelInfo, id string) bool {
	for _, c := range channels {
		if c.ID == id {
			return true
		}
	}
	return false
}
