package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"pickems-bot/app"
	"pickems-bot/store"

	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/time/rate"
)

type fakeDirectory struct {
	botGuilds []app.GuildRef
	admins    map[string]bool // guildID -> is admin
	adminErr  error
	channels  []app.ChannelInfo

	channelCalls int
}

func (f *fakeDirectory) BotGuilds(context.Context) ([]app.GuildRef, error) { return f.botGuilds, nil }
func (f *fakeDirectory) IsGuildAdmin(_ context.Context, guildID, _ string) (bool, error) {
	return f.admins[guildID], f.adminErr
}
func (f *fakeDirectory) GuildChannels(context.Context, string) ([]app.ChannelInfo, error) {
	f.channelCalls++
	return f.channels, nil
}

type adminEnv struct {
	t         *testing.T
	srv       *Server
	handler   http.Handler
	store     *app.MockStore
	dir       *fakeDirectory
	discord   *httptest.Server
	mu        sync.Mutex
	revoked   bool
	tokenErr  bool
	exchanges int
}

func newAdminEnv(t *testing.T) *adminEnv {
	t.Helper()
	e := &adminEnv{t: t}

	mux := http.NewServeMux()
	mux.HandleFunc("/oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.exchanges++
		if e.tokenErr || r.FormValue("code") != "good-code" {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "tok"})
	})
	mux.HandleFunc("/oauth2/token/revoke", func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		e.revoked = r.FormValue("token") == "tok"
		e.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/users/@me", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"id": "user-1", "username": "alice"})
	})
	mux.HandleFunc("/users/@me/guilds", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"id": "g1", "name": "Guild One", "permissions": "8"},
			{"id": "g2", "name": "Not Admin", "permissions": "0"},
			{"id": "g3", "name": "Bot Missing", "permissions": "8"},
			{"id": "g4", "name": "Big Perms", "permissions": "2199023255551"},
		})
	})
	e.discord = httptest.NewServer(mux)
	t.Cleanup(e.discord.Close)

	e.store = app.NewMockStore("swiss", "Playoffs")
	format := "swiss"
	e.store.Tournaments = []store.Tournament{
		{ID: 2, Source: "pandascore", ExternalID: "2", SeriesID: "2", Name: "New Event", Round: "Playoffs", Format: &format},
		{ID: 3, Source: "pandascore", ExternalID: "2", SeriesID: "2", Name: "New Event", Round: "Finals", Format: &format},
	}
	channelID := "chan-1"
	tName, round := "Old Event", "Stage 1"
	e.store.GuildConfigs = []store.GuildConfig{{GuildID: "g1", ResultsChannelID: &channelID, TournamentName: &tName, Round: &round}}

	e.dir = &fakeDirectory{
		botGuilds: []app.GuildRef{{ID: "g1"}, {ID: "g2"}, {ID: "g4"}},
		admins:    map[string]bool{"g1": true, "g4": true},
		channels:  []app.ChannelInfo{{ID: "chan-1", Name: "general"}, {ID: "chan-2", Name: "major"}, {ID: "th-1", Name: "general > cologne", IsThread: true}},
	}

	srv, h := buildServer(Config{
		API: app.NewTestApp(e.store),
		Admin: &AdminConfig{
			ClientID:     "client-id",
			ClientSecret: "client-secret",
			RedirectURL:  "http://example.test/admin/callback",
			Directory:    e.dir,
			SessionTTL:   time.Hour,
		},
	})
	srv.admin.oauth.apiBase = e.discord.URL
	e.srv, e.handler = srv, h
	return e
}

func (e *adminEnv) do(req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec
}

// login runs the real login and callback handlers and returns the session cookie and csrf token.
func (e *adminEnv) login() (*http.Cookie, string) {
	e.t.Helper()
	rec := e.do(httptest.NewRequest(http.MethodGet, "/admin/login", nil))
	if rec.Code != http.StatusFound {
		e.t.Fatalf("login: expected 302, got %d", rec.Code)
	}
	var stateC *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == stateCookie {
			stateC = c
		}
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || stateC == nil {
		e.t.Fatalf("login: bad redirect or missing state cookie")
	}

	req := httptest.NewRequest(http.MethodGet, "/admin/callback?code=good-code&state="+url.QueryEscape(loc.Query().Get("state")), nil)
	req.AddCookie(stateC)
	rec = e.do(req)
	if rec.Code != http.StatusSeeOther {
		e.t.Fatalf("callback: expected 303, got %d: %s", rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			sess, err := e.store.GetAdminSession(req.Context(), hashToken(c.Value))
			if err != nil {
				e.t.Fatalf("session not stored: %v", err)
			}
			return c, sess.CSRFToken
		}
	}
	e.t.Fatal("callback did not set a session cookie")
	return nil, ""
}

func authed(method, target string, body string, c *http.Cookie, csrf string) *http.Request {
	var req *http.Request
	if body != "" {
		req = httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		req = httptest.NewRequest(method, target, nil)
	}
	req.AddCookie(c)
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	return req
}

func TestAdminDisabledWithoutConfig(t *testing.T) {
	_, h := buildServer(Config{})
	for _, path := range []string{"/admin/", "/static/htmx.min.js"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: expected 404 with admin disabled, got %d", path, rec.Code)
		}
	}
}

func TestNewAdminState_Validation(t *testing.T) {
	dir := &fakeDirectory{}
	cases := map[string]AdminConfig{
		"missing client id": {ClientSecret: "s", RedirectURL: "http://x.test/admin/callback", Directory: dir},
		"missing secret":    {ClientID: "c", RedirectURL: "http://x.test/admin/callback", Directory: dir},
		"missing directory": {ClientID: "c", ClientSecret: "s", RedirectURL: "http://x.test/admin/callback"},
		"bad redirect":      {ClientID: "c", ClientSecret: "s", RedirectURL: "not a url", Directory: dir},
		"non-http redirect": {ClientID: "c", ClientSecret: "s", RedirectURL: "ftp://x.test/cb", Directory: dir},
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := cfg
			if _, err := newAdminState(&cfg); err == nil {
				t.Error("expected an error")
			}
		})
	}
}

func TestNewAdminState_SecureCookiesFollowScheme(t *testing.T) {
	a, err := newAdminState(&AdminConfig{ClientID: "c", ClientSecret: "s", RedirectURL: "https://x.test/admin/callback", Directory: &fakeDirectory{}})
	if err != nil || !a.secureCookies {
		t.Errorf("expected secure cookies for https, got (%v, %v)", a, err)
	}
	if a.sessionTTL != defaultSessionTTL {
		t.Errorf("expected default session ttl, got %v", a.sessionTTL)
	}
}

func TestIndex_UnauthenticatedShowsLogin(t *testing.T) {
	e := newAdminEnv(t)
	rec := e.do(httptest.NewRequest(http.MethodGet, "/admin/", nil))

	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Sign in with Discord") {
		t.Fatalf("expected login page, got %d", rec.Code)
	}
	for header, want := range map[string]string{
		"X-Content-Type-Options": "nosniff",
		"Cache-Control":          "no-store",
	} {
		if got := rec.Header().Get(header); got != want {
			t.Errorf("%s: got %q, want %q", header, got, want)
		}
	}
	if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Error("expected a CSP that forbids framing")
	}
}

func TestStaticHTMX_Served(t *testing.T) {
	e := newAdminEnv(t)
	rec := e.do(httptest.NewRequest(http.MethodGet, "/static/htmx.min.js", nil))

	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "htmx") {
		t.Fatalf("expected htmx script, got %d", rec.Code)
	}
}

func TestLogin_RedirectsToDiscordWithState(t *testing.T) {
	e := newAdminEnv(t)
	rec := e.do(httptest.NewRequest(http.MethodGet, "/admin/login", nil))

	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	q := loc.Query()
	if q.Get("client_id") != "client-id" || q.Get("scope") != "identify guilds" || q.Get("response_type") != "code" {
		t.Errorf("unexpected authorize params: %v", q)
	}
	if q.Get("redirect_uri") != "http://example.test/admin/callback" || q.Get("state") == "" {
		t.Errorf("missing redirect_uri or state: %v", q)
	}

	var stateC *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == stateCookie {
			stateC = c
		}
	}
	if stateC == nil || stateC.Value != q.Get("state") {
		t.Fatal("expected a state cookie matching the state parameter")
	}
	if !stateC.HttpOnly || stateC.SameSite != http.SameSiteLaxMode || stateC.Path != "/admin" {
		t.Errorf("state cookie flags wrong: %+v", stateC)
	}
}

func TestCallback_RejectsBadState(t *testing.T) {
	e := newAdminEnv(t)

	noCookie := e.do(httptest.NewRequest(http.MethodGet, "/admin/callback?code=good-code&state=abc", nil))
	if noCookie.Code != http.StatusBadRequest {
		t.Errorf("missing state cookie: expected 400, got %d", noCookie.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/admin/callback?code=good-code&state=other", nil)
	req.AddCookie(&http.Cookie{Name: stateCookie, Value: "abc"})
	if rec := e.do(req); rec.Code != http.StatusBadRequest {
		t.Errorf("mismatched state: expected 400, got %d", rec.Code)
	}
	if len(e.store.AdminSessions) != 0 {
		t.Error("no session should be created on a bad state")
	}
}

func TestCallback_DeclinedConsentShowsLogin(t *testing.T) {
	e := newAdminEnv(t)
	req := httptest.NewRequest(http.MethodGet, "/admin/callback?error=access_denied&state=abc", nil)
	req.AddCookie(&http.Cookie{Name: stateCookie, Value: "abc"})
	rec := e.do(req)

	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "cancelled") {
		t.Errorf("expected login page with a cancelled message, got %d", rec.Code)
	}
}

func TestCallback_ExchangeFailure(t *testing.T) {
	e := newAdminEnv(t)
	e.mu.Lock()
	e.tokenErr = true
	e.mu.Unlock()

	req := httptest.NewRequest(http.MethodGet, "/admin/callback?code=good-code&state=abc", nil)
	req.AddCookie(&http.Cookie{Name: stateCookie, Value: "abc"})
	if rec := e.do(req); rec.Code != http.StatusBadGateway {
		t.Errorf("expected 502, got %d", rec.Code)
	}
}

func TestCallback_StoresOnlyAdminGuildsTheBotIsIn(t *testing.T) {
	e := newAdminEnv(t)
	c, _ := e.login()

	sess, err := e.store.GetAdminSession(context.Background(), hashToken(c.Value))
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, g := range sess.Guilds {
		ids = append(ids, g.ID)
	}
	if strings.Join(ids, ",") != "g1,g4" {
		t.Errorf("expected guilds g1,g4, got %v", ids)
	}
	if sess.UserID != "user-1" || sess.Username != "alice" {
		t.Errorf("unexpected user: %+v", sess)
	}
	if !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Secure {
		t.Errorf("session cookie flags wrong for http redirect: %+v", c)
	}
	if _, ok := e.store.AdminSessions[c.Value]; ok {
		t.Error("the raw cookie value must not be the stored key")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.revoked {
		t.Error("expected the access token to be revoked after login")
	}
}

func TestIndex_ListsAdminGuilds(t *testing.T) {
	e := newAdminEnv(t)
	c, csrf := e.login()

	rec := e.do(authed(http.MethodGet, "/admin/", "", c, ""))
	body := rec.Body.String()
	for _, want := range []string{"Guild One", "Big Perms", "alice", csrf} {
		if !strings.Contains(body, want) {
			t.Errorf("expected body to contain %q", want)
		}
	}
	for _, unwanted := range []string{"Not Admin", "Bot Missing"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("body should not contain %q", unwanted)
		}
	}
}

func TestGuildPage_RendersConfigsAndChannels(t *testing.T) {
	e := newAdminEnv(t)
	c, _ := e.login()

	rec := e.do(authed(http.MethodGet, "/admin/guilds/g1", "", c, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"Old Event", "Stage 1", "#major", "(thread) general &gt; cologne", "New Event", "Release notes"} {
		if !strings.Contains(body, want) {
			t.Errorf("expected body to contain %q", want)
		}
	}
}

func TestGuildRoute_AccessControl(t *testing.T) {
	e := newAdminEnv(t)
	c, _ := e.login()

	t.Run("no session redirects to login", func(t *testing.T) {
		rec := e.do(httptest.NewRequest(http.MethodGet, "/admin/guilds/g1", nil))
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin/" {
			t.Errorf("got %d %q", rec.Code, rec.Header().Get("Location"))
		}
	})
	t.Run("no session htmx gets HX-Redirect", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/admin/guilds/g1/rounds", nil)
		req.Header.Set("HX-Request", "true")
		rec := e.do(req)
		if rec.Code != http.StatusUnauthorized || rec.Header().Get("HX-Redirect") != "/admin/" {
			t.Errorf("got %d %q", rec.Code, rec.Header().Get("HX-Redirect"))
		}
	})
	t.Run("guild not in session is 404", func(t *testing.T) {
		for _, g := range []string{"g2", "g3", "unknown"} {
			if rec := e.do(authed(http.MethodGet, "/admin/guilds/"+g, "", c, "")); rec.Code != http.StatusNotFound {
				t.Errorf("%s: expected 404, got %d", g, rec.Code)
			}
		}
	})
	t.Run("demoted since login is 404", func(t *testing.T) {
		e.dir.admins["g1"] = false
		defer func() { e.dir.admins["g1"] = true }()
		if rec := e.do(authed(http.MethodGet, "/admin/guilds/g1", "", c, "")); rec.Code != http.StatusNotFound {
			t.Errorf("expected 404, got %d", rec.Code)
		}
	})
	t.Run("discord lookup failure is 503", func(t *testing.T) {
		e.dir.adminErr = errors.New("discord down")
		defer func() { e.dir.adminErr = nil }()
		if rec := e.do(authed(http.MethodGet, "/admin/guilds/g1", "", c, "")); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("expected 503, got %d", rec.Code)
		}
	})
	t.Run("expired session", func(t *testing.T) {
		for k, v := range e.store.AdminSessions {
			v.ExpiresAt = time.Now().Add(-time.Minute)
			e.store.AdminSessions[k] = v
		}
		rec := e.do(authed(http.MethodGet, "/admin/guilds/g1", "", c, ""))
		if rec.Code != http.StatusSeeOther {
			t.Errorf("expected redirect to login, got %d", rec.Code)
		}
	})
}

func TestSaveChannel_Success(t *testing.T) {
	e := newAdminEnv(t)
	c, csrf := e.login()

	rec := e.do(authed(http.MethodPost, "/admin/guilds/g1/channels", "channel_id=chan-2&tournament=New+Event&round=Playoffs", c, csrf))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Saved.") {
		t.Fatalf("expected saved partial, got %d: %s", rec.Code, rec.Body.String())
	}
	got := e.store.UpsertedGuildConfig
	if got == nil || got.GuildID != "g1" || *got.ResultsChannelID != "chan-2" || *got.TournamentID != 2 {
		t.Errorf("unexpected upsert: %+v", got)
	}
	if strings.Contains(rec.Body.String(), "<html") {
		t.Error("expected a partial, not a full page")
	}
}

func TestSaveChannel_Rejections(t *testing.T) {
	e := newAdminEnv(t)
	c, csrf := e.login()

	cases := []struct {
		name, body, want string
	}{
		{"missing fields", "channel_id=chan-2", "Choose a channel, tournament and round."},
		{"channel from another guild", "channel_id=other-guild-chan&tournament=New+Event&round=Playoffs", "does not belong to this server"},
		{"unknown tournament", "channel_id=chan-2&tournament=Nope&round=Playoffs", "not found"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			e.store.UpsertedGuildConfig = nil
			rec := e.do(authed(http.MethodPost, "/admin/guilds/g1/channels", tt.body, c, csrf))
			if !strings.Contains(rec.Body.String(), tt.want) {
				t.Errorf("expected %q in body, got %s", tt.want, rec.Body.String())
			}
			if e.store.UpsertedGuildConfig != nil {
				t.Error("nothing should be saved")
			}
		})
	}
}

func TestSaveChannel_TournamentAlreadyTrackedInAnotherChannel(t *testing.T) {
	e := newAdminEnv(t)
	c, csrf := e.login()
	e.store.UpsertGuildConfigError = &pgconn.PgError{Code: "23505"}

	rec := e.do(authed(http.MethodPost, "/admin/guilds/g1/channels", "channel_id=chan-2&tournament=New+Event&round=Playoffs", c, csrf))
	if !strings.Contains(rec.Body.String(), "already tracked in another channel") {
		t.Errorf("expected the duplicate tournament message, got %s", rec.Body.String())
	}
}

func TestWrites_RequireCSRF(t *testing.T) {
	e := newAdminEnv(t)
	c, csrf := e.login()
	form := "channel_id=chan-2&tournament=New+Event&round=Playoffs"

	t.Run("missing token", func(t *testing.T) {
		if rec := e.do(authed(http.MethodPost, "/admin/guilds/g1/channels", form, c, "")); rec.Code != http.StatusForbidden {
			t.Errorf("expected 403, got %d", rec.Code)
		}
	})
	t.Run("wrong token", func(t *testing.T) {
		if rec := e.do(authed(http.MethodPost, "/admin/guilds/g1/channels", form, c, "wrong")); rec.Code != http.StatusForbidden {
			t.Errorf("expected 403, got %d", rec.Code)
		}
	})
	t.Run("cross-site fetch metadata", func(t *testing.T) {
		req := authed(http.MethodPost, "/admin/guilds/g1/channels", form, c, csrf)
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		if rec := e.do(req); rec.Code != http.StatusForbidden {
			t.Errorf("expected 403, got %d", rec.Code)
		}
	})
	t.Run("remove without token", func(t *testing.T) {
		if rec := e.do(authed(http.MethodPost, "/admin/guilds/g1/channels/chan-1/remove", "", c, "")); rec.Code != http.StatusForbidden {
			t.Errorf("expected 403, got %d", rec.Code)
		}
	})
	if e.store.UpsertedGuildConfig != nil || e.store.DeletedGuildConfig != nil {
		t.Error("no write should have happened")
	}
}

func TestSaveChannel_OtherGuildIsForbiddenEvenWithValidSession(t *testing.T) {
	e := newAdminEnv(t)
	c, csrf := e.login()

	rec := e.do(authed(http.MethodPost, "/admin/guilds/g2/channels", "channel_id=chan-2&tournament=New+Event&round=Playoffs", c, csrf))
	if rec.Code != http.StatusNotFound || e.store.UpsertedGuildConfig != nil {
		t.Errorf("expected 404 and no write, got %d", rec.Code)
	}
}

func TestRemoveChannel(t *testing.T) {
	e := newAdminEnv(t)
	c, csrf := e.login()

	rec := e.do(authed(http.MethodPost, "/admin/guilds/g1/channels/chan-1/remove", "", c, csrf))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Removed.") {
		t.Fatalf("expected removed partial, got %d", rec.Code)
	}
	if e.store.DeletedGuildConfig == nil || *e.store.DeletedGuildConfig != [2]string{"g1", "chan-1"} {
		t.Errorf("unexpected delete: %v", e.store.DeletedGuildConfig)
	}
}

func TestRemoveChannel_StoreError(t *testing.T) {
	e := newAdminEnv(t)
	c, csrf := e.login()
	e.store.DeleteGuildConfigError = errors.New("boom")

	rec := e.do(authed(http.MethodPost, "/admin/guilds/g1/channels/chan-1/remove", "", c, csrf))
	if !strings.Contains(rec.Body.String(), "Could not remove") {
		t.Errorf("expected an error message, got %s", rec.Body.String())
	}
}

func TestRounds_ReturnsOptions(t *testing.T) {
	e := newAdminEnv(t)
	c, _ := e.login()

	rec := e.do(authed(http.MethodGet, "/admin/guilds/g1/rounds?tournament=New+Event", "", c, ""))
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, `value="Playoffs"`) || !strings.Contains(body, `value="Finals"`) {
		t.Errorf("unexpected rounds partial: %d %s", rec.Code, body)
	}
}

func TestRounds_StoreError(t *testing.T) {
	e := newAdminEnv(t)
	c, _ := e.login()
	e.store.ListRoundsError = errors.New("boom")

	if rec := e.do(authed(http.MethodGet, "/admin/guilds/g1/rounds?tournament=x", "", c, "")); rec.Code != http.StatusInternalServerError {
		t.Errorf("expected 500, got %d", rec.Code)
	}
}

func TestLogout(t *testing.T) {
	e := newAdminEnv(t)
	c, csrf := e.login()

	bad := authed(http.MethodPost, "/admin/logout", "csrf_token=wrong", c, "")
	if rec := e.do(bad); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 without a valid token, got %d", rec.Code)
	}

	good := authed(http.MethodPost, "/admin/logout", "csrf_token="+csrf, c, "")
	rec := e.do(good)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d", rec.Code)
	}
	if len(e.store.AdminSessions) != 0 {
		t.Error("expected the session to be deleted server-side")
	}
	if rec := e.do(authed(http.MethodGet, "/admin/guilds/g1", "", c, "")); rec.Code != http.StatusSeeOther {
		t.Errorf("expected the old cookie to stop working, got %d", rec.Code)
	}
}

func TestLogout_WithoutSessionJustClearsCookie(t *testing.T) {
	e := newAdminEnv(t)
	rec := e.do(httptest.NewRequest(http.MethodPost, "/admin/logout", nil))
	if rec.Code != http.StatusSeeOther {
		t.Errorf("expected 303, got %d", rec.Code)
	}
}

func TestGuildPage_StoreFailureIs500(t *testing.T) {
	e := newAdminEnv(t)
	c, _ := e.login()
	e.store.ListGuildConfigsError = errors.New("boom")

	if rec := e.do(authed(http.MethodGet, "/admin/guilds/g1", "", c, "")); rec.Code != http.StatusInternalServerError {
		t.Errorf("expected 500, got %d", rec.Code)
	}
}

func TestDiscordUserGuild_IsAdmin(t *testing.T) {
	cases := map[string]bool{
		"8":             true,
		"0":             false,
		"32":            false, // Manage Server alone is not enough
		"40":            true,
		"2199023255551": true,
		"not-a-number":  false,
		"":              false,
	}
	for perms, want := range cases {
		if got := (discordUserGuild{Permissions: perms}).isAdmin(); got != want {
			t.Errorf("permissions %q: got %v, want %v", perms, got, want)
		}
	}
}

func TestHashToken_DeterministicAndDistinct(t *testing.T) {
	first, second := hashToken("a"), hashToken("a")
	if first != second || first == hashToken("b") || first == "a" {
		t.Error("hashToken must be deterministic, collision-free for distinct inputs, and not the identity")
	}
}

func TestWebhookRoute_OnlyWhenPageSet(t *testing.T) {
	_, without := buildServer(Config{})
	rec := httptest.NewRecorder()
	without.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/webhooks/liquipedia", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("expected 404 without a Liquipedia page, got %d", rec.Code)
	}

	_, with := buildServer(Config{Page: "Some/Page"})
	rec = httptest.NewRecorder()
	with.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/webhooks/liquipedia", nil))
	if rec.Code == http.StatusNotFound {
		t.Error("expected the webhook route to be registered when a page is set")
	}
}

func TestEditChannel_RendersFormWithCurrentValues(t *testing.T) {
	e := newAdminEnv(t)
	tName, round := "New Event", "Finals"
	e.store.GuildConfigs[0].TournamentName, e.store.GuildConfigs[0].Round = &tName, &round
	c, _ := e.login()

	rec := e.do(authed(http.MethodGet, "/admin/guilds/g1/channels/chan-1/edit", "", c, ""))
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	for _, want := range []string{
		`name="channel_id" value="chan-1"`,
		`name="edit" value="1"`,
		`<option value="New Event" selected>`,
		`<option value="Finals" selected>`,
		`<option value="Playoffs">`,
		"Cancel",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("expected body to contain %q\n%s", want, body)
		}
	}
	if strings.Contains(body, "<html") {
		t.Error("expected a partial")
	}
}

func TestEditChannel_UnconfiguredChannelShowsNoForm(t *testing.T) {
	e := newAdminEnv(t)
	c, _ := e.login()

	rec := e.do(authed(http.MethodGet, "/admin/guilds/g1/channels/not-configured/edit", "", c, ""))
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `class="editing"`) {
		t.Errorf("expected the plain table, got %d", rec.Code)
	}
}

func TestEditChannel_RequiresAdminOfThatGuild(t *testing.T) {
	e := newAdminEnv(t)
	c, _ := e.login()

	if rec := e.do(authed(http.MethodGet, "/admin/guilds/g2/channels/chan-1/edit", "", c, "")); rec.Code != http.StatusNotFound {
		t.Errorf("expected 404, got %d", rec.Code)
	}
}

func TestConfigsPartial_CancelReturnsPlainTableWithEditButtons(t *testing.T) {
	e := newAdminEnv(t)
	c, _ := e.login()

	rec := e.do(authed(http.MethodGet, "/admin/guilds/g1/channels", "", c, ""))
	body := rec.Body.String()
	if rec.Code != http.StatusOK || strings.Contains(body, `class="editing"`) {
		t.Fatalf("unexpected partial: %d", rec.Code)
	}
	if !strings.Contains(body, "/admin/guilds/g1/channels/chan-1/edit") {
		t.Error("expected each row to link to its edit form")
	}
}

func TestEditThenSave_ChangesRoundOnly(t *testing.T) {
	e := newAdminEnv(t)
	c, csrf := e.login()

	rec := e.do(authed(http.MethodPost, "/admin/guilds/g1/channels", "edit=1&channel_id=chan-1&tournament=New+Event&round=Finals", c, csrf))
	if !strings.Contains(rec.Body.String(), "Saved.") {
		t.Fatalf("expected saved, got %s", rec.Body.String())
	}
	got := e.store.UpsertedGuildConfig
	if got == nil || *got.ResultsChannelID != "chan-1" || *got.TournamentID != 3 || *got.Round != "Finals" {
		t.Errorf("unexpected upsert: %+v", got)
	}
}

func TestGuildPage_SearchableSelectsAndScript(t *testing.T) {
	e := newAdminEnv(t)
	c, _ := e.login()

	body := e.do(authed(http.MethodGet, "/admin/guilds/g1", "", c, "")).Body.String()
	if strings.Count(body, "data-combobox") != 3 {
		t.Errorf("expected the channel, tournament and round selects to be searchable, got %d", strings.Count(body, "data-combobox"))
	}
	if !strings.Contains(body, "/static/combobox.js") {
		t.Error("expected the page to load the filter script")
	}
	if rec := e.do(httptest.NewRequest(http.MethodGet, "/static/combobox.js", nil)); rec.Code != http.StatusOK {
		t.Errorf("expected the script to be served, got %d", rec.Code)
	}
}

func TestSaveChannel_SuccessSignalsFlashAndReset(t *testing.T) {
	e := newAdminEnv(t)
	c, csrf := e.login()

	rec := e.do(authed(http.MethodPost, "/admin/guilds/g1/channels", "channel_id=chan-2&tournament=New+Event&round=Playoffs", c, csrf))
	body := rec.Body.String()
	if rec.Header().Get("X-Saved") != "1" {
		t.Error("expected X-Saved so the page can reset the add form")
	}
	if !strings.Contains(body, `id="flash" hx-swap-oob="true" class="flash ok"`) || !strings.Contains(body, "Saved.") {
		t.Errorf("expected an out-of-band success flash, got %s", body)
	}
}

func TestSaveChannel_FailureFlashesErrorWithoutReset(t *testing.T) {
	e := newAdminEnv(t)
	c, csrf := e.login()

	rec := e.do(authed(http.MethodPost, "/admin/guilds/g1/channels", "channel_id=chan-2&tournament=Nope&round=Playoffs", c, csrf))
	body := rec.Body.String()
	if rec.Header().Get("X-Saved") != "" {
		t.Error("the form must not reset on failure")
	}
	if !strings.Contains(body, `class="flash error"`) || !strings.Contains(body, `role="alert"`) {
		t.Errorf("expected an error flash, got %s", body)
	}
}

func TestRemoveChannel_Flashes(t *testing.T) {
	e := newAdminEnv(t)
	c, csrf := e.login()

	body := e.do(authed(http.MethodPost, "/admin/guilds/g1/channels/chan-1/remove", "", c, csrf)).Body.String()
	if !strings.Contains(body, `class="flash ok"`) || !strings.Contains(body, "Removed.") {
		t.Errorf("expected a removed flash, got %s", body)
	}
}

func TestGuildPage_HasSingleFlashRegionAndAddFormID(t *testing.T) {
	e := newAdminEnv(t)
	c, _ := e.login()

	body := e.do(authed(http.MethodGet, "/admin/guilds/g1", "", c, "")).Body.String()
	if strings.Count(body, `id="flash"`) != 1 {
		t.Errorf("expected exactly one flash region, got %d", strings.Count(body, `id="flash"`))
	}
	if !strings.Contains(body, `id="add-form"`) || !strings.Contains(body, "/static/admin.js") {
		t.Error("expected the add form id and the reset script")
	}
}

func TestErrorPages_AreStyledHTMLWithWayBack(t *testing.T) {
	e := newAdminEnv(t)
	c, _ := e.login()

	cases := []struct {
		name   string
		req    *http.Request
		status int
		link   string
	}{
		{"unknown path", httptest.NewRequest(http.MethodGet, "/admin/nope", nil), http.StatusNotFound, `href="/admin/"`},
		{"guild not administered", authed(http.MethodGet, "/admin/guilds/g2", "", c, ""), http.StatusNotFound, `href="/admin/"`},
		{"missing csrf", authed(http.MethodPost, "/admin/guilds/g1/channels", "channel_id=c", c, ""), http.StatusForbidden, `href="/admin/"`},
		{"bad oauth state", httptest.NewRequest(http.MethodGet, "/admin/callback?code=x&state=y", nil), http.StatusBadRequest, `href="/admin/login"`},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			rec := e.do(tt.req)
			body := rec.Body.String()
			if rec.Code != tt.status {
				t.Fatalf("expected %d, got %d", tt.status, rec.Code)
			}
			if !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") || !strings.Contains(body, "<html") {
				t.Errorf("expected a full html page, got %q", body)
			}
			if !strings.Contains(body, tt.link) || !strings.Contains(body, `role="alert"`) {
				t.Errorf("expected a message and a link back, got %s", body)
			}
		})
	}
}

func TestErrorPages_HTMXRequestsGetPlainResponse(t *testing.T) {
	e := newAdminEnv(t)
	c, _ := e.login()

	req := authed(http.MethodGet, "/admin/guilds/g2/rounds", "", c, "")
	req.Header.Set("HX-Request", "true")
	rec := e.do(req)

	if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "<html") {
		t.Errorf("expected a plain 404 for htmx, got %d %q", rec.Code, rec.Body.String())
	}
}

func TestSaveChannel_UnexpectedErrorGetsGenericMessage(t *testing.T) {
	e := newAdminEnv(t)
	c, csrf := e.login()
	e.store.UpsertGuildConfigError = errors.New("connection refused")

	body := e.do(authed(http.MethodPost, "/admin/guilds/g1/channels", "channel_id=chan-2&tournament=New+Event&round=Playoffs", c, csrf)).Body.String()
	if !strings.Contains(body, "Could not save. Try again") || strings.Contains(body, "was not found") {
		t.Errorf("a database failure must not be reported as a missing tournament, got %s", body)
	}
}

func TestGuildPage_HTMXConfigSetsTimeout(t *testing.T) {
	e := newAdminEnv(t)
	body := e.do(httptest.NewRequest(http.MethodGet, "/admin/", nil)).Body.String()
	if !strings.Contains(body, `"timeout":15000`) {
		t.Error("expected htmx to give up on stuck requests")
	}
}

func TestUnauthenticated_StaleCookieRedirectsWithExpiredNotice(t *testing.T) {
	e := newAdminEnv(t)

	req := httptest.NewRequest(http.MethodGet, "/admin/guilds/g1", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "stale"})
	rec := e.do(req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin/?expired=1" {
		t.Fatalf("got %d %q", rec.Code, rec.Header().Get("Location"))
	}

	htmx := httptest.NewRequest(http.MethodPost, "/admin/guilds/g1/channels", nil)
	htmx.AddCookie(&http.Cookie{Name: sessionCookie, Value: "stale"})
	htmx.Header.Set("HX-Request", "true")
	if got := e.do(htmx).Header().Get("HX-Redirect"); got != "/admin/?expired=1" {
		t.Errorf("expected htmx redirect with the expired flag, got %q", got)
	}
}

func TestUnauthenticated_NoCookieIsNotReportedAsExpired(t *testing.T) {
	e := newAdminEnv(t)

	rec := e.do(httptest.NewRequest(http.MethodGet, "/admin/guilds/g1", nil))
	if rec.Header().Get("Location") != "/admin/" {
		t.Errorf("expected a plain redirect, got %q", rec.Header().Get("Location"))
	}
}

func TestLoginPage_ExpiredNotice(t *testing.T) {
	e := newAdminEnv(t)

	with := e.do(httptest.NewRequest(http.MethodGet, "/admin/?expired=1", nil)).Body.String()
	if !strings.Contains(with, "Your session expired") {
		t.Error("expected the expired notice")
	}
	without := e.do(httptest.NewRequest(http.MethodGet, "/admin/", nil)).Body.String()
	if strings.Contains(without, "Your session expired") {
		t.Error("the notice must only show when asked for")
	}
}

func TestIndex_NoServersExplainsRequirements(t *testing.T) {
	e := newAdminEnv(t)
	e.dir.botGuilds = nil
	c, _ := e.login()

	body := e.do(authed(http.MethodGet, "/admin/", "", c, "")).Body.String()
	for _, want := range []string{"PickemsBot has been added to it", "Administrator permission", `href="/admin/login"`} {
		if !strings.Contains(body, want) {
			t.Errorf("expected body to contain %q", want)
		}
	}
}

func TestIndex_WithServersOffersRefresh(t *testing.T) {
	e := newAdminEnv(t)
	c, _ := e.login()

	body := e.do(authed(http.MethodGet, "/admin/", "", c, "")).Body.String()
	if !strings.Contains(body, "Missing a server?") || !strings.Contains(body, `href="/admin/login"`) {
		t.Error("expected a way to refresh the server list")
	}
}

func TestSaveChannel_EditsConfiguredChannelMissingFromDiscordList(t *testing.T) {
	e := newAdminEnv(t)
	c, csrf := e.login()
	archived := "archived-thread"
	e.store.GuildConfigs[0].ResultsChannelID = &archived

	page := e.do(authed(http.MethodGet, "/admin/guilds/g1", "", c, "")).Body.String()
	if !strings.Contains(page, "Archived or unlisted channel (archived-thread)") {
		t.Errorf("expected a readable label for the archived thread, got %s", page)
	}

	rec := e.do(authed(http.MethodPost, "/admin/guilds/g1/channels", "edit=1&channel_id=archived-thread&tournament=New+Event&round=Finals", c, csrf))
	if !strings.Contains(rec.Body.String(), "Saved.") {
		t.Fatalf("expected saved, got %s", rec.Body.String())
	}
	if got := e.store.UpsertedGuildConfig; got == nil || *got.ResultsChannelID != archived || *got.TournamentID != 3 {
		t.Errorf("unexpected upsert: %+v", got)
	}
}

func TestSaveChannel_EditFlagDoesNotAllowForeignChannel(t *testing.T) {
	e := newAdminEnv(t)
	c, csrf := e.login()

	body := e.do(authed(http.MethodPost, "/admin/guilds/g1/channels", "edit=1&channel_id=other-guild-chan&tournament=New+Event&round=Finals", c, csrf)).Body.String()
	if !strings.Contains(body, "does not belong to this server") || e.store.UpsertedGuildConfig != nil {
		t.Errorf("expected a rejection and no write, got %s", body)
	}
}

func TestSaveChannel_AddDoesNotOverwriteConfiguredChannel(t *testing.T) {
	e := newAdminEnv(t)
	c, csrf := e.login()

	rec := e.do(authed(http.MethodPost, "/admin/guilds/g1/channels", "channel_id=chan-1&tournament=New+Event&round=Finals", c, csrf))
	if !strings.Contains(rec.Body.String(), "already configured") || rec.Header().Get("X-Saved") != "" {
		t.Errorf("expected an already configured error, got %s", rec.Body.String())
	}
	if e.store.UpsertedGuildConfig != nil {
		t.Error("the existing config must not be overwritten")
	}
}

func TestSaveChannel_ListConfigsFailureIs500(t *testing.T) {
	e := newAdminEnv(t)
	c, csrf := e.login()
	e.store.ListGuildConfigsError = errors.New("boom")

	rec := e.do(authed(http.MethodPost, "/admin/guilds/g1/channels", "channel_id=chan-2&tournament=New+Event&round=Finals", c, csrf))
	if rec.Code != http.StatusInternalServerError || e.store.UpsertedGuildConfig != nil {
		t.Errorf("expected 500 and no write, got %d", rec.Code)
	}
}

// disconnectStore cancels the request as soon as a config write commits, and
// records the context state seen by the pool update that follows.
type disconnectStore struct {
	*app.MockStore
	disconnect context.CancelFunc
	poolCtxErr error
	poolCalls  int
}

func (d *disconnectStore) UpsertGuildConfig(ctx context.Context, cfg store.GuildConfig) error {
	defer d.disconnect()
	return d.MockStore.UpsertGuildConfig(ctx, cfg)
}

func (d *disconnectStore) DeleteGuildConfig(ctx context.Context, guildID, channelID string) error {
	defer d.disconnect()
	return d.MockStore.DeleteGuildConfig(ctx, guildID, channelID)
}

func (d *disconnectStore) TournamentStillReferenced(ctx context.Context, id int) (bool, error) {
	d.poolCalls++
	d.poolCtxErr = ctx.Err()
	return d.MockStore.TournamentStillReferenced(ctx, id)
}

func TestConfigWrites_FinishAfterClientDisconnect(t *testing.T) {
	cases := map[string]struct{ path, body string }{
		"save":   {"/admin/guilds/g1/channels", "edit=1&channel_id=chan-1&tournament=New+Event&round=Finals"},
		"remove": {"/admin/guilds/g1/channels/chan-1/remove", ""},
	}
	for name, tt := range cases {
		t.Run(name, func(t *testing.T) {
			e := newAdminEnv(t)
			c, csrf := e.login()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ds := &disconnectStore{MockStore: e.store, disconnect: cancel}
			e.srv.api.Store = ds

			e.do(authed(http.MethodPost, tt.path, tt.body, c, csrf).WithContext(ctx))

			if ctx.Err() == nil || ds.poolCalls == 0 {
				t.Fatal("expected a disconnect followed by a pool update")
			}
			if ds.poolCtxErr != nil {
				t.Errorf("the pool update must survive a disconnect, got %v", ds.poolCtxErr)
			}
		})
	}
}

func TestStart_NoRoutesDoesNotOpenPort(t *testing.T) {
	// An unusable address makes Start fail if it tries to listen.
	const badAddr = "256.0.0.1:bad"
	cases := map[string]*AdminConfig{
		"admin not configured": nil,
		"invalid redirect url": {ClientID: "c", ClientSecret: "s", RedirectURL: "x.test/admin/callback", Directory: &fakeDirectory{}},
	}
	for name, admin := range cases {
		t.Run(name, func(t *testing.T) {
			if err := Start(Config{Addr: badAddr, Admin: admin}); err != nil {
				t.Errorf("expected nil, got %v", err)
			}
		})
	}
	if err := Start(Config{Addr: badAddr, Page: "Some/Page"}); err == nil {
		t.Error("expected a listen error when the webhook is enabled")
	}
}

func TestBuildServer_InvalidAdminKeepsWebhook(t *testing.T) {
	_, h := buildServer(Config{Page: "Some/Page", Admin: &AdminConfig{RedirectURL: "bad"}})
	for path, want := range map[string]int{"/webhooks/liquipedia": http.StatusMethodNotAllowed, "/admin/": http.StatusNotFound} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != want {
			t.Errorf("%s: expected %d, got %d", path, want, rec.Code)
		}
	}
}

func TestCallback_RateLimitedBeforeCallingDiscord(t *testing.T) {
	e := newAdminEnv(t)
	e.srv.admin.callbacks = rate.NewLimiter(0, 2)

	callback := func() int {
		req := httptest.NewRequest(http.MethodGet, "/admin/callback?code=junk&state=a", nil)
		req.AddCookie(&http.Cookie{Name: stateCookie, Value: "a"})
		return e.do(req).Code
	}
	for i := 0; i < 2; i++ {
		if got := callback(); got != http.StatusBadGateway {
			t.Errorf("callback %d: expected 502, got %d", i, got)
		}
	}
	for i := 0; i < 5; i++ {
		if got := callback(); got != http.StatusTooManyRequests {
			t.Errorf("expected 429 over the limit, got %d", got)
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.exchanges != 2 {
		t.Errorf("expected 2 token requests to reach Discord, got %d", e.exchanges)
	}
}

func TestCallback_InvalidStateDoesNotUseTheLimit(t *testing.T) {
	e := newAdminEnv(t)
	e.srv.admin.callbacks = rate.NewLimiter(0, 1)

	for i := 0; i < 3; i++ {
		e.do(httptest.NewRequest(http.MethodGet, "/admin/callback?code=junk&state=a", nil))
	}
	e.login()
}

func TestRemoveChannel_UnknownChannelNeverReachesTheStore(t *testing.T) {
	e := newAdminEnv(t)
	c, csrf := e.login()

	body := e.do(authed(http.MethodPost, "/admin/guilds/g1/channels/made-up/remove", "", c, csrf)).Body.String()
	if !strings.Contains(body, "not configured") || e.store.DeletedGuildConfig != nil {
		t.Errorf("expected a rejection and no delete, got %s", body)
	}
}

func TestRemoveChannel_ListConfigsFailureIs500(t *testing.T) {
	e := newAdminEnv(t)
	c, csrf := e.login()
	e.store.ListGuildConfigsError = errors.New("boom")

	rec := e.do(authed(http.MethodPost, "/admin/guilds/g1/channels/chan-1/remove", "", c, csrf))
	if rec.Code != http.StatusInternalServerError || e.store.DeletedGuildConfig != nil {
		t.Errorf("expected 500 and no delete, got %d", rec.Code)
	}
}

func TestSaveChannel_FetchesChannelsOnce(t *testing.T) {
	e := newAdminEnv(t)
	c, csrf := e.login()

	e.do(authed(http.MethodPost, "/admin/guilds/g1/channels", "channel_id=chan-2&tournament=New+Event&round=Playoffs", c, csrf))
	if e.dir.channelCalls != 1 {
		t.Errorf("expected one channel lookup per save, got %d", e.dir.channelCalls)
	}
}

func TestReleaseNotes_SaveAndTurnOff(t *testing.T) {
	e := newAdminEnv(t)
	e.srv.api.Release = app.Release{Version: "4.1"}
	c, csrf := e.login()
	save := func(body string) string {
		return e.do(authed(http.MethodPost, "/admin/guilds/g1/release-notes", body, c, csrf)).Body.String()
	}

	body := save("channel_id=chan-2")
	if !strings.Contains(body, "Saved.") || !strings.Contains(body, `<option value="chan-2" selected>`) || strings.Contains(body, "<html") {
		t.Errorf("expected a saved partial with the channel selected, got %s", body)
	}
	want := store.ReleaseSubscription{GuildID: "g1", ChannelID: "chan-2", LastAnnouncedVersion: "4.1"}
	if len(e.store.ReleaseSubscriptions) != 1 || e.store.ReleaseSubscriptions[0] != want {
		t.Errorf("unexpected subscriptions: %+v", e.store.ReleaseSubscriptions)
	}
	if page := e.do(authed(http.MethodGet, "/admin/guilds/g1", "", c, "")).Body.String(); !strings.Contains(page, `<option value="chan-2" selected>`) {
		t.Error("expected the guild page to show the saved channel")
	}

	if body := save("channel_id="); !strings.Contains(body, "Saved.") || len(e.store.ReleaseSubscriptions) != 0 {
		t.Errorf("expected release notes to be off, got %s", body)
	}
}

func TestReleaseNotes_RejectsForeignChannelButKeepsUnlistedCurrent(t *testing.T) {
	e := newAdminEnv(t)
	e.store.ReleaseSubscriptions = []store.ReleaseSubscription{{GuildID: "g1", ChannelID: "archived"}}
	c, csrf := e.login()
	save := func(channel string) string {
		return e.do(authed(http.MethodPost, "/admin/guilds/g1/release-notes", "channel_id="+channel, c, csrf)).Body.String()
	}

	if body := save("other-guild-chan"); !strings.Contains(body, "does not belong to this server") || e.store.ReleaseSubscriptions[0].ChannelID != "archived" {
		t.Errorf("expected a rejection, got %s", body)
	}
	if body := save("archived"); !strings.Contains(body, "Saved.") || !strings.Contains(body, "unlisted channel (archived)") {
		t.Errorf("expected the current channel to be kept, got %s", body)
	}
}

func TestReleaseNotes_RequiresCSRFAndAdmin(t *testing.T) {
	e := newAdminEnv(t)
	c, csrf := e.login()

	if rec := e.do(authed(http.MethodPost, "/admin/guilds/g1/release-notes", "channel_id=chan-1", c, "")); rec.Code != http.StatusForbidden {
		t.Errorf("no csrf token: expected 403, got %d", rec.Code)
	}
	if rec := e.do(authed(http.MethodPost, "/admin/guilds/g2/release-notes", "channel_id=chan-1", c, csrf)); rec.Code != http.StatusNotFound {
		t.Errorf("other guild: expected 404, got %d", rec.Code)
	}
	if len(e.store.ReleaseSubscriptions) != 0 {
		t.Error("nothing should be saved")
	}
}

func TestReleaseNotes_StoreErrorIs500(t *testing.T) {
	e := newAdminEnv(t)
	c, csrf := e.login()
	e.store.ReleaseError = errors.New("boom")

	if rec := e.do(authed(http.MethodPost, "/admin/guilds/g1/release-notes", "channel_id=chan-1", c, csrf)); rec.Code != http.StatusInternalServerError {
		t.Errorf("expected 500, got %d", rec.Code)
	}
}
