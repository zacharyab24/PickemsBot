/* directory.go
 * Read-only Discord lookups (guilds, admin status, channels) used by the admin web page.
 * Author: Zachary Bower
 */

package bot

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"time"

	"pickems-bot/app"

	"github.com/bwmarrin/discordgo"
)

var errNotConnected = errors.New("discord session is not connected")

const (
	lookupTimeout        = 5 * time.Second
	maxConcurrentLookups = 4
)

// guildREST is the subset of *discordgo.Session the directory lookups use.
type guildREST interface {
	UserGuilds(limit int, beforeID, afterID string, withCounts bool, options ...discordgo.RequestOption) ([]*discordgo.UserGuild, error)
	Guild(guildID string, options ...discordgo.RequestOption) (*discordgo.Guild, error)
	GuildMember(guildID, userID string, options ...discordgo.RequestOption) (*discordgo.Member, error)
	GuildChannels(guildID string, options ...discordgo.RequestOption) ([]*discordgo.Channel, error)
	GuildThreadsActive(guildID string, options ...discordgo.RequestOption) (*discordgo.ThreadsList, error)
}

var _ guildREST = (*discordgo.Session)(nil)

func (b *Bot) setREST(r guildREST) {
	b.restMu.Lock()
	defer b.restMu.Unlock()
	b.rest = r
	b.lookupSlots = make(chan struct{}, maxConcurrentLookups)
}

// lookup runs call against the Discord REST client, giving up after
// lookupTimeout or when ctx ends. discordgo can sleep on a rate limit bucket
// without watching ctx, so call runs in its own goroutine and keeps its slot
// until it returns, which bounds how many can be stuck at once.
func lookup[T any](ctx context.Context, b *Bot, call func(rest guildREST, opts ...discordgo.RequestOption) (T, error)) (T, error) {
	var zero T
	b.restMu.RLock()
	rest, slots := b.rest, b.lookupSlots
	b.restMu.RUnlock()
	if rest == nil {
		return zero, errNotConnected
	}

	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return zero, ctx.Err()
	}

	type result struct {
		val T
		err error
	}
	done := make(chan result, 1)
	go func() {
		defer func() { <-slots }()
		val, err := call(rest, discordgo.WithContext(ctx), discordgo.WithRetryOnRatelimit(false))
		done <- result{val, err}
	}()
	select {
	case r := <-done:
		return r.val, r.err
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

// isNoAccess reports whether Discord answered that the guild or member is
// missing or not visible to the bot, as opposed to failing to answer.
func isNoAccess(err error) bool {
	var restErr *discordgo.RESTError
	if !errors.As(err, &restErr) || restErr.Response == nil {
		return false
	}
	return restErr.Response.StatusCode == http.StatusForbidden || restErr.Response.StatusCode == http.StatusNotFound
}

// BotGuilds returns every guild the bot is a member of.
func (b *Bot) BotGuilds(ctx context.Context) ([]app.GuildRef, error) {
	return lookup(ctx, b, func(rest guildREST, opts ...discordgo.RequestOption) ([]app.GuildRef, error) {
		const pageSize = 200
		var (
			out   []app.GuildRef
			after string
		)
		for {
			page, err := rest.UserGuilds(pageSize, "", after, false, opts...)
			if err != nil {
				return nil, fmt.Errorf("BotGuilds: %w", err)
			}
			for _, g := range page {
				out = append(out, app.GuildRef{ID: g.ID, Name: g.Name})
			}
			if len(page) < pageSize {
				return out, nil
			}
			after = page[len(page)-1].ID
		}
	})
}

// IsGuildAdmin reports whether the user owns the guild or holds a role with the
// Administrator permission. It is false when the bot or the user is not in the
// guild, and an error means Discord could not be asked.
func (b *Bot) IsGuildAdmin(ctx context.Context, guildID, userID string) (bool, error) {
	isAdmin, err := lookup(ctx, b, func(rest guildREST, opts ...discordgo.RequestOption) (bool, error) {
		guild, err := rest.Guild(guildID, opts...)
		if err != nil {
			return false, err
		}
		if guild.OwnerID == userID {
			return true, nil
		}
		member, err := rest.GuildMember(guildID, userID, opts...)
		if err != nil {
			return false, err
		}
		return memberIsAdmin(guild, member), nil
	})
	if isNoAccess(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("IsGuildAdmin: %w", err)
	}
	return isAdmin, nil
}

// memberIsAdmin reports whether a member role or @everyone (role id == guild id) grants Administrator.
func memberIsAdmin(guild *discordgo.Guild, member *discordgo.Member) bool {
	held := make(map[string]bool, len(member.Roles)+1)
	held[guild.ID] = true
	for _, id := range member.Roles {
		held[id] = true
	}
	for _, role := range guild.Roles {
		if held[role.ID] && role.Permissions&discordgo.PermissionAdministrator != 0 {
			return true
		}
	}
	return false
}

// GuildChannels returns the guild's text channels and active threads, channels first.
func (b *Bot) GuildChannels(ctx context.Context, guildID string) ([]app.ChannelInfo, error) {
	return lookup(ctx, b, func(rest guildREST, opts ...discordgo.RequestOption) ([]app.ChannelInfo, error) {
		channels, err := rest.GuildChannels(guildID, opts...)
		if err != nil {
			return nil, fmt.Errorf("GuildChannels: %w", err)
		}
		threads, err := rest.GuildThreadsActive(guildID, opts...)
		if err != nil {
			return nil, fmt.Errorf("GuildChannels: %w", err)
		}
		return selectableChannels(channels, threads.Threads), nil
	})
}

// selectableChannels keeps text channels and threads, each group sorted by name.
func selectableChannels(channels, threads []*discordgo.Channel) []app.ChannelInfo {
	names := make(map[string]string, len(channels))
	var text []app.ChannelInfo
	for _, c := range channels {
		names[c.ID] = c.Name
		if c.Type == discordgo.ChannelTypeGuildText || c.Type == discordgo.ChannelTypeGuildNews {
			text = append(text, app.ChannelInfo{ID: c.ID, Name: c.Name})
		}
	}

	var threadInfos []app.ChannelInfo
	for _, t := range threads {
		name := t.Name
		if parent, ok := names[t.ParentID]; ok {
			name = parent + " > " + t.Name
		}
		threadInfos = append(threadInfos, app.ChannelInfo{ID: t.ID, Name: name, IsThread: true})
	}

	byName := func(s []app.ChannelInfo) {
		sort.Slice(s, func(i, j int) bool { return s[i].Name < s[j].Name })
	}
	byName(text)
	byName(threadInfos)
	return append(text, threadInfos...)
}
