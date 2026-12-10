/* discord_oauth.go
 * Minimal Discord OAuth2 client for the admin page login (authorization code flow).
 * Author: Zachary Bower
 */

package web

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	defaultDiscordAuthURL = "https://discord.com/oauth2/authorize"
	defaultDiscordAPIBase = "https://discord.com/api/v10"
	oauthScopes           = "identify guilds"
	maxOAuthResponseBytes = 1 << 20
	permissionAdmin       = 1 << 3
)

// oauthClient talks to Discord for the login flow. The base URLs are fields so tests can point them at a stub.
type oauthClient struct {
	clientID     string
	clientSecret string
	redirectURL  string
	authURL      string
	apiBase      string
	http         *http.Client
}

func newOAuthClient(clientID, clientSecret, redirectURL string) *oauthClient {
	return &oauthClient{
		clientID:     clientID,
		clientSecret: clientSecret,
		redirectURL:  redirectURL,
		authURL:      defaultDiscordAuthURL,
		apiBase:      defaultDiscordAPIBase,
		http:         &http.Client{Timeout: 5 * time.Second},
	}
}

// authorizeURL builds the Discord consent URL carrying the CSRF state.
func (c *oauthClient) authorizeURL(state string) string {
	q := url.Values{}
	q.Set("client_id", c.clientID)
	q.Set("redirect_uri", c.redirectURL)
	q.Set("response_type", "code")
	q.Set("scope", oauthScopes)
	q.Set("state", state)
	q.Set("prompt", "none")
	return c.authURL + "?" + q.Encode()
}

// exchangeCode trades an authorization code for an access token.
func (c *oauthClient) exchangeCode(ctx context.Context, code string) (string, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", c.redirectURL)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBase+"/oauth2/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(url.QueryEscape(c.clientID), url.QueryEscape(c.clientSecret))

	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := c.do(req, &out); err != nil {
		return "", fmt.Errorf("exchange code: %w", err)
	}
	if out.AccessToken == "" {
		return "", fmt.Errorf("exchange code: empty access token")
	}
	return out.AccessToken, nil
}

// revoke invalidates the access token. Best effort: the token is short-lived and never stored.
func (c *oauthClient) revoke(ctx context.Context, token string) {
	form := url.Values{}
	form.Set("token", token)
	form.Set("token_type_hint", "access_token")

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBase+"/oauth2/token/revoke", strings.NewReader(form.Encode()))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(url.QueryEscape(c.clientID), url.QueryEscape(c.clientSecret))
	_ = c.do(req, nil)
}

type discordUser struct {
	ID       string `json:"id"`
	Username string `json:"username"`
}

type discordUserGuild struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Owner       bool   `json:"owner"`
	Permissions string `json:"permissions"`
}

// isAdmin reports whether the user holds the Administrator permission in the guild.
// Discord reports the owner's permissions as a full bitfield, so owners pass too.
func (g discordUserGuild) isAdmin() bool {
	perms, err := strconv.ParseUint(g.Permissions, 10, 64)
	if err != nil {
		return false
	}
	return perms&permissionAdmin != 0
}

func (c *oauthClient) fetchUser(ctx context.Context, token string) (discordUser, error) {
	var u discordUser
	if err := c.get(ctx, token, "/users/@me", &u); err != nil {
		return discordUser{}, fmt.Errorf("fetch user: %w", err)
	}
	if u.ID == "" {
		return discordUser{}, fmt.Errorf("fetch user: empty user id")
	}
	return u, nil
}

func (c *oauthClient) fetchGuilds(ctx context.Context, token string) ([]discordUserGuild, error) {
	var guilds []discordUserGuild
	if err := c.get(ctx, token, "/users/@me/guilds", &guilds); err != nil {
		return nil, fmt.Errorf("fetch guilds: %w", err)
	}
	return guilds, nil
}

func (c *oauthClient) get(ctx context.Context, token, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiBase+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return c.do(req, out)
}

func (c *oauthClient) do(req *http.Request, out any) error {
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOAuthResponseBytes))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("discord returned status %d", resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(body, out)
}
