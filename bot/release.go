/* release.go
 * Posts the changelog of a new release to every server that opted in.
 */

package bot

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"pickems-bot/app"

	"github.com/bwmarrin/discordgo"
)

const (
	changelogURL         = "https://github.com/zacharyab24/PickemsBot/blob/main/CHANGELOG.md"
	maxReleaseNotes      = 3500 // leaves room for the link under Discord's 4096 limit
	releasePostTimeout   = 30 * time.Second
	releaseNoteCutNotice = "..."
)

// messageSender is the subset of *discordgo.Session used to post release notes.
type messageSender interface {
	ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, options ...discordgo.RequestOption) (*discordgo.Message, error)
}

// announceRelease posts the current release to every opted-in guild that has
// not had it yet. A guild that cannot be posted to is logged and skipped, and
// is tried again the next time the bot starts.
func (b *Bot) announceRelease(ctx context.Context, sender messageSender) {
	pending, err := b.APIPtr.PendingReleaseSubscriptions(ctx)
	if err != nil {
		b.logger().Error("failed to list release subscriptions", "error", err)
		return
	}
	for _, sub := range pending {
		log := b.logger().With("guild_id", sub.GuildID, "channel_id", sub.ChannelID, "version", b.APIPtr.Release.Version)

		sendCtx, cancel := context.WithTimeout(ctx, releasePostTimeout)
		_, err := sender.ChannelMessageSendComplex(sub.ChannelID, releaseMessage(b.APIPtr.Release), discordgo.WithContext(sendCtx))
		cancel()
		if isNoAccess(err) {
			log.Warn("no access to the release notes channel, skipping", "error", err)
			continue
		}
		if err != nil {
			log.Error("failed to post release notes, skipping", "error", err)
			continue
		}
		if err := b.APIPtr.MarkReleaseAnnounced(ctx, sub.GuildID); err != nil {
			log.Error("posted release notes but failed to record it, they may be posted again", "error", err)
			continue
		}
		log.Info("posted release notes")
	}
}

func releaseMessage(r app.Release) *discordgo.MessageSend {
	link := fmt.Sprintf("[Full changelog](%s)", changelogURL)
	return &discordgo.MessageSend{
		Embeds: []*discordgo.MessageEmbed{{
			Title:       "PickemsBot " + r.Version,
			Description: strings.TrimSpace(trimNotes(r.Notes, maxReleaseNotes) + "\n\n" + link),
			Color:       0x5865f2,
		}},
		AllowedMentions: &discordgo.MessageAllowedMentions{},
	}
}

// trimNotes shortens notes to at most limit characters. It cuts between
// paragraphs where it can, then between lines, then mid-line.
func trimNotes(notes string, limit int) string {
	if utf8.RuneCountInString(notes) <= limit {
		return notes
	}
	cut := string([]rune(notes)[:limit-len(releaseNoteCutNotice)-1])
	for _, sep := range []string{"\n\n", "\n"} {
		if i := strings.LastIndex(cut, sep); i > 0 {
			cut = cut[:i]
			break
		}
	}
	return cut + "\n" + releaseNoteCutNotice
}
