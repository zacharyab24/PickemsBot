package bot

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

	"pickems-bot/app"
	"pickems-bot/store"

	"github.com/bwmarrin/discordgo"
)

type fakeSender struct {
	sent map[string]*discordgo.MessageSend
	errs map[string]error
}

func (f *fakeSender) ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	if err := f.errs[channelID]; err != nil {
		return nil, err
	}
	if f.sent == nil {
		f.sent = map[string]*discordgo.MessageSend{}
	}
	f.sent[channelID] = data
	return &discordgo.Message{}, nil
}

func releaseBot(subs ...store.ReleaseSubscription) (*Bot, *app.MockStore) {
	mockStore := app.NewMockStore("swiss", "test_round")
	mockStore.ReleaseSubscriptions = subs
	api := app.NewTestApp(mockStore)
	api.Release = app.Release{Version: "4.1", Notes: "- something new"}
	return &Bot{APIPtr: api}, mockStore
}

func TestAnnounceRelease_PostsOncePerRelease(t *testing.T) {
	b, mockStore := releaseBot(
		store.ReleaseSubscription{GuildID: "g1", ChannelID: "c1", LastAnnouncedVersion: "4.0"},
		store.ReleaseSubscription{GuildID: "g2", ChannelID: "c2", LastAnnouncedVersion: "4.1"},
	)
	sender := &fakeSender{}
	b.announceRelease(context.Background(), sender)

	if len(sender.sent) != 1 || sender.sent["c1"] == nil {
		t.Fatalf("expected one post to c1, got %v", sender.sent)
	}
	embed := sender.sent["c1"].Embeds[0]
	if !strings.Contains(embed.Title, "4.1") || !strings.Contains(embed.Description, "- something new") || !strings.Contains(embed.Description, changelogURL) {
		t.Errorf("unexpected embed: %+v", embed)
	}
	if m := sender.sent["c1"].AllowedMentions; m == nil || len(m.Parse) != 0 {
		t.Error("release notes must never ping anyone")
	}

	// A restart on the same version stays quiet.
	restarted := &fakeSender{}
	b.announceRelease(context.Background(), restarted)
	if len(restarted.sent) != 0 || mockStore.ReleaseSubscriptions[0].LastAnnouncedVersion != "4.1" {
		t.Errorf("expected no repeat post, got %v", restarted.sent)
	}
}

func TestAnnounceRelease_FailedGuildsAreSkippedAndRetriedLater(t *testing.T) {
	b, mockStore := releaseBot(
		store.ReleaseSubscription{GuildID: "g1", ChannelID: "no-access"},
		store.ReleaseSubscription{GuildID: "g2", ChannelID: "broken"},
		store.ReleaseSubscription{GuildID: "g3", ChannelID: "ok"},
	)
	sender := &fakeSender{errs: map[string]error{
		"no-access": &discordgo.RESTError{Response: &http.Response{StatusCode: http.StatusForbidden}},
		"broken":    errors.New("boom"),
	}}
	b.announceRelease(context.Background(), sender)

	if sender.sent["ok"] == nil {
		t.Error("a failing guild must not stop the others")
	}
	for i, want := range []string{"", "", "4.1"} {
		if got := mockStore.ReleaseSubscriptions[i].LastAnnouncedVersion; got != want {
			t.Errorf("guild %d: last announced %q, want %q", i, got, want)
		}
	}
}

func TestAnnounceRelease_StoreErrorPostsNothing(t *testing.T) {
	b, mockStore := releaseBot(store.ReleaseSubscription{GuildID: "g1", ChannelID: "c1"})
	mockStore.ReleaseError = errors.New("boom")
	sender := &fakeSender{}
	b.announceRelease(context.Background(), sender)
	if len(sender.sent) != 0 {
		t.Errorf("expected no posts, got %v", sender.sent)
	}
}

func TestTrimNotes(t *testing.T) {
	cases := map[string]struct {
		in    string
		limit int
		want  string
	}{
		"fits":           {"abc", 3, "abc"},
		"paragraph":      {"intro\n\nlist:\n- one\n- two", 16, "intro\n..."},
		"line":           {"- one\n- two\n- three", 16, "- one\n- two\n..."},
		"one long line":  {"abcdefghij", 8, "abcd\n..."},
		"multibyte runs": {strings.Repeat("é", 10), 8, "éééé\n..."},
	}
	for name, tt := range cases {
		t.Run(name, func(t *testing.T) {
			got := trimNotes(tt.in, tt.limit)
			if got != tt.want || utf8.RuneCountInString(got) > tt.limit {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestConfigReleaseNotes(t *testing.T) {
	channelArg := &discordgo.ApplicationCommandInteractionDataOption{
		Name: "channel", Type: discordgo.ApplicationCommandOptionChannel, Value: "news-1",
	}
	run := func(b *Bot, args ...*discordgo.ApplicationCommandInteractionDataOption) string {
		session := NewMockDiscordSession()
		b.guildConfigInteractionHandler(session, makeConfigInteraction(adminPerms, configSub("release-notes", args...)))
		return session.SentInteractions[0].Response.Data.Content
	}

	b, mockStore := releaseBot()
	if got := run(b, channelArg); !strings.Contains(got, "<#news-1>") {
		t.Errorf("unexpected reply: %q", got)
	}
	want := store.ReleaseSubscription{GuildID: "test_guild", ChannelID: "news-1", LastAnnouncedVersion: "4.1"}
	if len(mockStore.ReleaseSubscriptions) != 1 || mockStore.ReleaseSubscriptions[0] != want {
		t.Errorf("unexpected subscriptions: %+v", mockStore.ReleaseSubscriptions)
	}

	if got := run(b); !strings.Contains(got, "off") || len(mockStore.ReleaseSubscriptions) != 0 {
		t.Errorf("expected release notes off, got %q %+v", got, mockStore.ReleaseSubscriptions)
	}

	mockStore.ReleaseError = errors.New("boom")
	if got := run(b, channelArg); !strings.Contains(got, "Could not") {
		t.Errorf("expected an error reply, got %q", got)
	}
}

func TestConfigView_ShowsReleaseChannel(t *testing.T) {
	b, mockStore := releaseBot(store.ReleaseSubscription{GuildID: "test_guild", ChannelID: "news-1"})
	view := func() string {
		session := NewMockDiscordSession()
		b.guildConfigInteractionHandler(session, makeConfigInteraction(adminPerms, configSub("view")))
		return session.SentInteractions[0].Response.Data.Content
	}
	if got := view(); !strings.Contains(got, "Release notes: <#news-1>") {
		t.Errorf("unexpected view: %q", got)
	}
	mockStore.ReleaseSubscriptions = nil
	if got := view(); !strings.Contains(got, "Release notes: *off*") {
		t.Errorf("unexpected view: %q", got)
	}
}
