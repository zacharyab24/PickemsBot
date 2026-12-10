/* directory.go
 * Read-only Discord lookups (guilds, admin status, channels) used by the admin web page.
 * Author: Zachary Bower
 */

package bot

import (
	"errors"
	"fmt"
	"sort"

	"pickems-bot/app"

	"github.com/bwmarrin/discordgo"
)

var errNotConnected = errors.New("discord session is not connected")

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
}

func (b *Bot) restClient() guildREST {
	b.restMu.RLock()
	defer b.restMu.RUnlock()
	return b.rest
}

// BotGuilds returns every guild the bot is a member of.
func (b *Bot) BotGuilds() ([]app.GuildRef, error) {
	rest := b.restClient()
	if rest == nil {
		return nil, errNotConnected
	}
	const pageSize = 200
	var (
		out   []app.GuildRef
		after string
	)
	for {
		page, err := rest.UserGuilds(pageSize, "", after, false)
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
}

// IsGuildAdmin reports whether the user owns the guild or holds a role with the
// Administrator permission. It errors if the bot is not in the guild.
func (b *Bot) IsGuildAdmin(guildID, userID string) (bool, error) {
	rest := b.restClient()
	if rest == nil {
		return false, errNotConnected
	}
	guild, err := rest.Guild(guildID)
	if err != nil {
		return false, fmt.Errorf("IsGuildAdmin: %w", err)
	}
	if guild.OwnerID == userID {
		return true, nil
	}
	member, err := rest.GuildMember(guildID, userID)
	if err != nil {
		return false, fmt.Errorf("IsGuildAdmin: %w", err)
	}
	return memberIsAdmin(guild, member), nil
}

// memberIsAdmin reports whether any of the member's roles, or @everyone (whose
// role id is the guild id), grants Administrator.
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
func (b *Bot) GuildChannels(guildID string) ([]app.ChannelInfo, error) {
	rest := b.restClient()
	if rest == nil {
		return nil, errNotConnected
	}
	channels, err := rest.GuildChannels(guildID)
	if err != nil {
		return nil, fmt.Errorf("GuildChannels: %w", err)
	}
	threads, err := rest.GuildThreadsActive(guildID)
	if err != nil {
		return nil, fmt.Errorf("GuildChannels: %w", err)
	}
	return selectableChannels(channels, threads.Threads), nil
}

// selectableChannels keeps text and announcement channels plus the given
// threads, with each group sorted by name. A thread's name is prefixed with
// its parent channel's name when the parent is known.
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
