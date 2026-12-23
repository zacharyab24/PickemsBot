/* admin.go
 * Admin settings pages: server-rendered html/template with htmx for partial updates.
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

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/time/rate"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

const (
	defaultSessionTTL  = 2 * time.Hour
	configWriteTimeout = 10 * time.Second

	// The callback calls Discord before the caller is authenticated, so it is
	// limited across all callers to protect the IP the bot shares.
	callbackInterval = time.Second
	callbackBurst    = 10
)

// GuildDirectory is the Discord-side lookups the admin page needs; the bot implements it.
type GuildDirectory interface {
	BotGuilds(ctx context.Context) ([]app.GuildRef, error)
	// IsGuildAdmin errors only when Discord could not be asked.
	IsGuildAdmin(ctx context.Context, guildID, userID string) (bool, error)
	GuildChannels(ctx context.Context, guildID string) ([]app.ChannelInfo, error)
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
	callbacks     *rate.Limiter
}

type configRow struct {
	ChannelID   string
	ChannelName string
	Tournament  string
	Round       string
}

// releaseView is the release notes setting of a guild.
type releaseView struct {
	ChannelID string // "" when release notes are off
	Unlisted  bool   // the channel is not in the guild's channel list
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
	EditChannel string   // channel id whose row is shown as an edit form
	EditRounds  []string // rounds offered while editing that row
	Release     releaseView
	Error       string
	Notice      string
	ErrorStatus int    // set on error pages
	BackHref    string // error page link target
	BackLabel   string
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
		callbacks:     rate.NewLimiter(rate.Every(callbackInterval), callbackBurst),
	}
	for _, name := range []string{"login", "index", "guild", "error"} {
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

	mux.HandleFunc("/admin/", s.secure(s.handleNotFound))
	mux.HandleFunc("GET /admin/{$}", s.secure(s.handleAdminIndex))
	mux.HandleFunc("GET /admin/login", s.secure(s.handleLogin))
	mux.HandleFunc("GET /admin/callback", s.secure(s.handleCallback))
	mux.HandleFunc("POST /admin/logout", s.secure(s.handleLogout))

	mux.HandleFunc("GET /admin/guilds/{guildID}", s.secure(s.guildRoute(s.handleGuildPage)))
	mux.HandleFunc("GET /admin/guilds/{guildID}/rounds", s.secure(s.guildRoute(s.handleRounds)))
	mux.HandleFunc("GET /admin/guilds/{guildID}/channels", s.secure(s.guildRoute(s.handleConfigs)))
	mux.HandleFunc("GET /admin/guilds/{guildID}/channels/{channelID}/edit", s.secure(s.guildRoute(s.handleEditChannel)))
	mux.HandleFunc("POST /admin/guilds/{guildID}/release-notes", s.secure(s.guildRoute(s.handleSaveReleaseNotes)))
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

// errorPage shows a styled error page for browser navigations. htmx requests get
// a plain response; the page script turns it into a message.
func (s *Server) errorPage(w http.ResponseWriter, r *http.Request, status int, msg, href, label string) {
	if r.Header.Get("HX-Request") == "true" {
		http.Error(w, msg, status)
		return
	}
	var buf bytes.Buffer
	view := adminView{Error: msg, ErrorStatus: status, BackHref: href, BackLabel: label}
	if err := s.admin.pages["error"].ExecuteTemplate(&buf, "layout", view); err != nil {
		s.logger().Error("failed to render error page", "error", err)
		http.Error(w, msg, status)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) handleNotFound(w http.ResponseWriter, r *http.Request) {
	s.errorPage(w, r, http.StatusNotFound, "That page does not exist.", "/admin/", "Back to servers")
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
		view := adminView{}
		if r.URL.Query().Get("expired") == "1" {
			view.Notice = "Your session expired. Sign in again to continue."
		}
		s.render(w, "login", "layout", view)
		return
	}
	s.render(w, "index", "layout", adminView{CSRF: sess.CSRFToken, Username: sess.Username, Guilds: sess.Guilds})
}

// guildHandler serves a guild-scoped route once the caller is verified as an admin of that guild.
type guildHandler func(w http.ResponseWriter, r *http.Request, sess store.AdminSession, guild store.AdminGuild)

// guildRoute checks the session, CSRF on writes, and live Discord admin status.
// A guild the caller does not administer is a 404 so its existence is not leaked.
func (s *Server) guildRoute(h guildHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, _, ok := s.currentSession(r)
		if !ok {
			s.unauthenticated(w, r)
			return
		}
		if r.Method != http.MethodGet && !s.validCSRF(r, sess) {
			s.errorPage(w, r, http.StatusForbidden, "Your session is out of date. Go back and reload the page.", "/admin/", "Back to servers")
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
			s.errorPage(w, r, http.StatusNotFound, "That server was not found, or you are not an administrator of it.", "/admin/", "Back to servers")
			return
		}

		isAdmin, err := s.admin.directory.IsGuildAdmin(r.Context(), guildID, sess.UserID)
		if err != nil {
			s.logger().Warn("admin check against discord failed", "guild_id", guildID, "error", err)
			s.errorPage(w, r, http.StatusServiceUnavailable, "Discord is not responding right now. Try again in a moment.", "/admin/", "Back to servers")
			return
		}
		if !isAdmin {
			s.errorPage(w, r, http.StatusNotFound, "That server was not found, or you are not an administrator of it.", "/admin/", "Back to servers")
			return
		}
		h(w, r, sess, guild)
	}
}

// unauthenticated sends a browser to the login page, or tells htmx to do so.
// A request that carried a session cookie gets an "expired" notice there.
func (s *Server) unauthenticated(w http.ResponseWriter, r *http.Request) {
	target := "/admin/"
	if _, err := r.Cookie(sessionCookie); err == nil {
		target += "?expired=1"
	}
	if r.Header.Get("HX-Request") == "true" {
		w.Header().Set("HX-Redirect", target)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (s *Server) handleGuildPage(w http.ResponseWriter, r *http.Request, sess store.AdminSession, guild store.AdminGuild) {
	view, err := s.guildView(r.Context(), sess, guild, nil, "")
	if err != nil {
		s.logger().Error("failed to load guild page", "guild_id", guild.ID, "error", err)
		s.errorPage(w, r, http.StatusInternalServerError, "Something went wrong on our side. Try again in a moment.", "/admin/", "Back to servers")
		return
	}
	s.render(w, "guild", "layout", view)
}

// guildView loads everything the guild page and its configs partial display.
// A nil channels is fetched from Discord.
func (s *Server) guildView(ctx context.Context, sess store.AdminSession, guild store.AdminGuild, channels []app.ChannelInfo, editChannel string) (adminView, error) {
	if channels == nil {
		var err error
		if channels, err = s.admin.directory.GuildChannels(ctx, guild.ID); err != nil {
			return adminView{}, err
		}
	}
	cfgs, err := s.api.ListConfigs(ctx, guild.ID)
	if err != nil {
		return adminView{}, err
	}
	tournaments, err := s.api.ListTournamentNames(ctx)
	if err != nil {
		return adminView{}, err
	}
	releaseChannel, err := s.api.ReleaseChannel(ctx, guild.ID)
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
		row := configRow{ChannelID: *c.ResultsChannelID, ChannelName: "Archived or unlisted channel (" + *c.ResultsChannelID + ")"}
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

	view := adminView{
		CSRF:        sess.CSRFToken,
		Username:    sess.Username,
		Guild:       guild,
		Rows:        rows,
		Channels:    channels,
		Tournaments: tournaments,
		Release:     newReleaseView(channels, releaseChannel),
	}
	for _, row := range rows {
		if row.ChannelID != editChannel {
			continue
		}
		view.EditChannel = editChannel
		if row.Tournament != "" {
			if view.EditRounds, err = s.api.ListRoundsForTournament(ctx, row.Tournament); err != nil {
				return adminView{}, err
			}
		}
	}
	return view, nil
}

// renderConfigs re-renders the channels partial with an optional message.
// channels is passed on to guildView.
func (s *Server) renderConfigs(w http.ResponseWriter, r *http.Request, sess store.AdminSession, guild store.AdminGuild, channels []app.ChannelInfo, notice, errMsg string) {
	view, err := s.guildView(r.Context(), sess, guild, channels, "")
	if err != nil {
		s.logger().Error("failed to load guild configs", "guild_id", guild.ID, "error", err)
		s.errorPage(w, r, http.StatusInternalServerError, "Something went wrong on our side. Try again in a moment.", "/admin/", "Back to servers")
		return
	}
	view.Notice, view.Error = notice, errMsg
	s.render(w, "guild", "configs_response", view)
}

func (s *Server) handleConfigs(w http.ResponseWriter, r *http.Request, sess store.AdminSession, guild store.AdminGuild) {
	s.renderConfigs(w, r, sess, guild, nil, "", "")
}

func (s *Server) handleEditChannel(w http.ResponseWriter, r *http.Request, sess store.AdminSession, guild store.AdminGuild) {
	view, err := s.guildView(r.Context(), sess, guild, nil, r.PathValue("channelID"))
	if err != nil {
		s.logger().Error("failed to load guild configs", "guild_id", guild.ID, "error", err)
		s.errorPage(w, r, http.StatusInternalServerError, "Something went wrong on our side. Try again in a moment.", "/admin/", "Back to servers")
		return
	}
	s.render(w, "guild", "configs", view)
}

func (s *Server) handleRounds(w http.ResponseWriter, r *http.Request, _ store.AdminSession, _ store.AdminGuild) {
	rounds, err := s.api.ListRoundsForTournament(r.Context(), r.URL.Query().Get("tournament"))
	if err != nil {
		s.logger().Error("failed to list rounds", "error", err)
		s.errorPage(w, r, http.StatusInternalServerError, "Something went wrong on our side. Try again in a moment.", "/admin/", "Back to servers")
		return
	}
	s.render(w, "guild", "rounds", rounds)
}

func (s *Server) handleSaveChannel(w http.ResponseWriter, r *http.Request, sess store.AdminSession, guild store.AdminGuild) {
	if err := r.ParseForm(); err != nil {
		s.errorPage(w, r, http.StatusBadRequest, "That request could not be understood.", "/admin/", "Back to servers")
		return
	}
	channelID, tournament, round := r.PostForm.Get("channel_id"), r.PostForm.Get("tournament"), r.PostForm.Get("round")
	if channelID == "" || tournament == "" || round == "" {
		s.renderConfigs(w, r, sess, guild, nil, "", "Choose a channel, tournament and round.")
		return
	}

	channels, err := s.admin.directory.GuildChannels(r.Context(), guild.ID)
	if err != nil {
		s.logger().Error("failed to list guild channels", "guild_id", guild.ID, "error", err)
		s.errorPage(w, r, http.StatusInternalServerError, "Something went wrong on our side. Try again in a moment.", "/admin/", "Back to servers")
		return
	}
	configured, err := s.channelConfigured(r.Context(), guild.ID, channelID)
	if err != nil {
		s.logger().Error("failed to list guild configs", "guild_id", guild.ID, "error", err)
		s.errorPage(w, r, http.StatusInternalServerError, "Something went wrong on our side. Try again in a moment.", "/admin/", "Back to servers")
		return
	}
	if configured && r.PostForm.Get("edit") != "1" {
		s.renderConfigs(w, r, sess, guild, channels, "", "That channel is already configured. Use Edit to change it.")
		return
	}
	// A configured channel can be missing from the list, e.g. an archived thread.
	if !configured && !channelInList(channels, channelID) {
		s.renderConfigs(w, r, sess, guild, channels, "", "That channel does not belong to this server.")
		return
	}

	ctx, cancel := configWriteContext(r)
	defer cancel()
	if _, err := s.api.SetConfigTournament(ctx, guild.ID, channelID, tournament, round); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			s.renderConfigs(w, r, sess, guild, channels, "", "That tournament is already tracked in another channel of this server.")
			return
		}
		s.logger().Warn("failed to save channel config", "guild_id", guild.ID, "channel_id", channelID, "error", err)
		if errors.Is(err, pgx.ErrNoRows) {
			s.renderConfigs(w, r, sess, guild, channels, "", "That tournament and round was not found. It may have finished or been removed.")
			return
		}
		s.renderConfigs(w, r, sess, guild, channels, "", "Could not save. Try again, and check the bot logs if it keeps failing.")
		return
	}
	s.logger().Info("admin page saved channel config", "guild_id", guild.ID, "channel_id", channelID, "user_id", sess.UserID)
	w.Header().Set("X-Saved", "1")
	s.renderConfigs(w, r, sess, guild, channels, "Saved.", "")
}

func newReleaseView(channels []app.ChannelInfo, channelID string) releaseView {
	return releaseView{ChannelID: channelID, Unlisted: channelID != "" && !channelInList(channels, channelID)}
}

// handleSaveReleaseNotes sets the guild's release notes channel, or turns
// release notes off when no channel is chosen.
func (s *Server) handleSaveReleaseNotes(w http.ResponseWriter, r *http.Request, sess store.AdminSession, guild store.AdminGuild) {
	if err := r.ParseForm(); err != nil {
		s.errorPage(w, r, http.StatusBadRequest, "That request could not be understood.", "/admin/", "Back to servers")
		return
	}
	fail := func(msg string, err error) {
		s.logger().Error(msg, "guild_id", guild.ID, "error", err)
		s.errorPage(w, r, http.StatusInternalServerError, "Something went wrong on our side. Try again in a moment.", "/admin/", "Back to servers")
	}
	channels, err := s.admin.directory.GuildChannels(r.Context(), guild.ID)
	if err != nil {
		fail("failed to list guild channels", err)
		return
	}
	current, err := s.api.ReleaseChannel(r.Context(), guild.ID)
	if err != nil {
		fail("failed to get release notes channel", err)
		return
	}

	view := adminView{Guild: guild, Channels: channels}
	channelID := r.PostForm.Get("channel_id")
	if channelID != "" && channelID != current && !channelInList(channels, channelID) {
		view.Release, view.Error = newReleaseView(channels, current), "That channel does not belong to this server."
		s.render(w, "guild", "release_response", view)
		return
	}
	if err := s.api.SetReleaseChannel(r.Context(), guild.ID, channelID); err != nil {
		fail("failed to save release notes channel", err)
		return
	}
	s.logger().Info("admin page saved release notes channel", "guild_id", guild.ID, "channel_id", channelID, "user_id", sess.UserID)
	view.Release, view.Notice = newReleaseView(channels, channelID), "Saved."
	s.render(w, "guild", "release_response", view)
}

func (s *Server) handleRemoveChannel(w http.ResponseWriter, r *http.Request, sess store.AdminSession, guild store.AdminGuild) {
	channelID := r.PathValue("channelID")
	// RemoveConfig keeps a lock per channel id, so only known ids may reach it.
	configured, err := s.channelConfigured(r.Context(), guild.ID, channelID)
	if err != nil {
		s.logger().Error("failed to list guild configs", "guild_id", guild.ID, "error", err)
		s.errorPage(w, r, http.StatusInternalServerError, "Something went wrong on our side. Try again in a moment.", "/admin/", "Back to servers")
		return
	}
	if !configured {
		s.renderConfigs(w, r, sess, guild, nil, "", "That channel is not configured.")
		return
	}

	ctx, cancel := configWriteContext(r)
	defer cancel()
	if err := s.api.RemoveConfig(ctx, guild.ID, channelID); err != nil {
		s.logger().Error("failed to remove channel config", "guild_id", guild.ID, "channel_id", channelID, "error", err)
		s.renderConfigs(w, r, sess, guild, nil, "", "Could not remove that channel.")
		return
	}
	s.logger().Info("admin page removed channel config", "guild_id", guild.ID, "channel_id", channelID, "user_id", sess.UserID)
	s.renderConfigs(w, r, sess, guild, nil, "Removed.", "")
}

// configWriteContext outlives a client disconnect, so a config change and the
// monitoring pool update that follows it both complete.
func configWriteContext(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.Context()), configWriteTimeout)
}

// channelConfigured reports whether the guild already has a config for the channel.
func (s *Server) channelConfigured(ctx context.Context, guildID, channelID string) (bool, error) {
	cfgs, err := s.api.ListConfigs(ctx, guildID)
	if err != nil {
		return false, err
	}
	for _, c := range cfgs {
		if c.ResultsChannelID != nil && *c.ResultsChannelID == channelID {
			return true, nil
		}
	}
	return false, nil
}

func channelInList(channels []app.ChannelInfo, id string) bool {
	for _, c := range channels {
		if c.ID == id {
			return true
		}
	}
	return false
}
