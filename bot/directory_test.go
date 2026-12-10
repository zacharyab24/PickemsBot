package bot

import (
	"errors"
	"testing"

	"github.com/bwmarrin/discordgo"
)

type fakeREST struct {
	userGuilds [][]*discordgo.UserGuild // one slice per call
	calls      int
	afterIDs   []string
	guild      *discordgo.Guild
	member     *discordgo.Member
	channels   []*discordgo.Channel
	threads    *discordgo.ThreadsList
	err        error
}

func (f *fakeREST) UserGuilds(_ int, _, afterID string, _ bool, _ ...discordgo.RequestOption) ([]*discordgo.UserGuild, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.afterIDs = append(f.afterIDs, afterID)
	if f.calls >= len(f.userGuilds) {
		return nil, nil
	}
	page := f.userGuilds[f.calls]
	f.calls++
	return page, nil
}

func (f *fakeREST) Guild(string, ...discordgo.RequestOption) (*discordgo.Guild, error) {
	return f.guild, f.err
}

func (f *fakeREST) GuildMember(string, string, ...discordgo.RequestOption) (*discordgo.Member, error) {
	return f.member, f.err
}

func (f *fakeREST) GuildChannels(string, ...discordgo.RequestOption) ([]*discordgo.Channel, error) {
	return f.channels, f.err
}

func (f *fakeREST) GuildThreadsActive(string, ...discordgo.RequestOption) (*discordgo.ThreadsList, error) {
	return f.threads, f.err
}

func TestDirectory_NotConnected(t *testing.T) {
	b := &Bot{}
	if _, err := b.BotGuilds(); !errors.Is(err, errNotConnected) {
		t.Errorf("BotGuilds: expected errNotConnected, got %v", err)
	}
	if _, err := b.IsGuildAdmin("g", "u"); !errors.Is(err, errNotConnected) {
		t.Errorf("IsGuildAdmin: expected errNotConnected, got %v", err)
	}
	if _, err := b.GuildChannels("g"); !errors.Is(err, errNotConnected) {
		t.Errorf("GuildChannels: expected errNotConnected, got %v", err)
	}
}

func TestBotGuilds_PaginatesUntilShortPage(t *testing.T) {
	full := make([]*discordgo.UserGuild, 200)
	for i := range full {
		full[i] = &discordgo.UserGuild{ID: "g" + string(rune('a'+i%26)) + string(rune('a'+i/26)), Name: "n"}
	}
	f := &fakeREST{userGuilds: [][]*discordgo.UserGuild{full, {{ID: "last", Name: "Last"}}}}
	b := &Bot{}
	b.setREST(f)

	got, err := b.BotGuilds()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 201 || got[200].ID != "last" {
		t.Errorf("expected 201 guilds ending in last, got %d", len(got))
	}
	if len(f.afterIDs) != 2 || f.afterIDs[0] != "" || f.afterIDs[1] != full[199].ID {
		t.Errorf("unexpected pagination cursors: %v", f.afterIDs)
	}
}

func TestBotGuilds_Error(t *testing.T) {
	b := &Bot{}
	b.setREST(&fakeREST{err: errors.New("boom")})
	if _, err := b.BotGuilds(); err == nil {
		t.Error("expected an error")
	}
}

func TestIsGuildAdmin(t *testing.T) {
	guild := &discordgo.Guild{
		ID:      "g1",
		OwnerID: "owner",
		Roles: []*discordgo.Role{
			{ID: "g1", Permissions: 0},
			{ID: "admin-role", Permissions: discordgo.PermissionAdministrator},
			{ID: "mod-role", Permissions: discordgo.PermissionManageGuild},
		},
	}
	tests := []struct {
		name   string
		userID string
		roles  []string
		want   bool
	}{
		{"owner", "owner", nil, true},
		{"administrator role", "u", []string{"admin-role"}, true},
		{"manage server only", "u", []string{"mod-role"}, false},
		{"no roles", "u", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := &Bot{}
			b.setREST(&fakeREST{guild: guild, member: &discordgo.Member{Roles: tt.roles}})
			got, err := b.IsGuildAdmin("g1", tt.userID)
			if err != nil || got != tt.want {
				t.Errorf("got (%v, %v), want (%v, nil)", got, err, tt.want)
			}
		})
	}
}

func TestMemberIsAdmin_EveryoneRoleGrantsAdmin(t *testing.T) {
	guild := &discordgo.Guild{ID: "g1", Roles: []*discordgo.Role{{ID: "g1", Permissions: discordgo.PermissionAdministrator}}}
	if !memberIsAdmin(guild, &discordgo.Member{}) {
		t.Error("expected @everyone with Administrator to grant admin")
	}
}

func TestIsGuildAdmin_BotNotInGuild(t *testing.T) {
	b := &Bot{}
	b.setREST(&fakeREST{err: errors.New("403")})
	if got, err := b.IsGuildAdmin("g1", "u"); err == nil || got {
		t.Errorf("expected (false, error), got (%v, %v)", got, err)
	}
}

func TestGuildChannels_FiltersAndSorts(t *testing.T) {
	f := &fakeREST{
		channels: []*discordgo.Channel{
			{ID: "c2", Name: "zeta", Type: discordgo.ChannelTypeGuildText},
			{ID: "cat", Name: "category", Type: discordgo.ChannelTypeGuildCategory},
			{ID: "voice", Name: "voice", Type: discordgo.ChannelTypeGuildVoice},
			{ID: "c1", Name: "alpha", Type: discordgo.ChannelTypeGuildNews},
		},
		threads: &discordgo.ThreadsList{Threads: []*discordgo.Channel{
			{ID: "t1", Name: "major", ParentID: "c1", Type: discordgo.ChannelTypeGuildPublicThread},
			{ID: "t2", Name: "orphan", ParentID: "gone", Type: discordgo.ChannelTypeGuildPublicThread},
		}},
	}
	b := &Bot{}
	b.setREST(f)

	got, err := b.GuildChannels("g1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var ids []string
	for _, c := range got {
		ids = append(ids, c.ID)
	}
	want := []string{"c1", "c2", "t1", "t2"}
	if len(ids) != len(want) {
		t.Fatalf("got %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("got %v, want %v", ids, want)
		}
	}
	if got[2].Name != "alpha > major" || !got[2].IsThread {
		t.Errorf("expected thread prefixed with parent, got %+v", got[2])
	}
	if got[3].Name != "orphan" {
		t.Errorf("expected orphan thread to keep its own name, got %q", got[3].Name)
	}
}

func TestGuildChannels_Error(t *testing.T) {
	b := &Bot{}
	b.setREST(&fakeREST{err: errors.New("boom")})
	if _, err := b.GuildChannels("g1"); err == nil {
		t.Error("expected an error")
	}
}
