package app

import (
	"errors"
	"os"
	"testing"

	"pickems-bot/store"
)

func TestLatestRelease(t *testing.T) {
	cases := map[string]struct {
		in   string
		want Release
	}{
		"first of several":   {"# Changelog\n\n## 4.1\nNew.\n\nMore:\n- a\n\n## 4.0\nOld.", Release{"4.1", "New.\n\nMore:\n- a"}},
		"skips unreleased":   {"# Changelog\n## Unreleased\n- wip\n## 4.0.1\n- a", Release{"4.0.1", "- a"}},
		"v prefix and crlf":  {"## v4.2\r\n- a\r\n- b\r\n", Release{"4.2", "- a\n- b"}},
		"subheadings stay":   {"## 1.0\n### Fixes\n- a", Release{"1.0", "### Fixes\n- a"}},
		"no release":         {"# Changelog\n\nNothing yet.", Release{}},
		"empty":              {"", Release{}},
		"entry without text": {"## 4.1\n## 4.0\n- old", Release{"4.1", ""}},
	}
	for name, tt := range cases {
		t.Run(name, func(t *testing.T) {
			if got := LatestRelease(tt.in); got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestLatestRelease_ParsesTheRealChangelog(t *testing.T) {
	raw, err := os.ReadFile("../CHANGELOG.md")
	if err != nil {
		t.Fatal(err)
	}
	if r := LatestRelease(string(raw)); r.Version == "" || r.Notes == "" {
		t.Errorf("CHANGELOG.md must start with a \"## <version>\" entry with notes, got %+v", r)
	}
}

func TestNewerVersion(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"4.1", "4.0", true},
		{"4.10", "4.9", true},
		{"4.0.1", "4.0", true},
		{"5", "4.9.9", true},
		{"4.0", "4.0", false},
		{"4.0.0", "4.0", false},
		{"4.0", "4.1", false}, // rollback
		{"4.0", "", true},
		{"", "", false},
	}
	for _, tt := range cases {
		if got := newerVersion(tt.a, tt.b); got != tt.want {
			t.Errorf("newerVersion(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
		}
	}
}

func TestPendingReleaseSubscriptions(t *testing.T) {
	mockStore := NewMockStore("swiss", "test_round")
	mockStore.ReleaseSubscriptions = []store.ReleaseSubscription{
		{GuildID: "behind", ChannelID: "c1", LastAnnouncedVersion: "4.0"},
		{GuildID: "current", ChannelID: "c2", LastAnnouncedVersion: "4.1"},
		{GuildID: "never", ChannelID: "c3"},
	}
	api := NewTestApp(mockStore)

	if got, err := api.PendingReleaseSubscriptions(bg()); err != nil || got != nil {
		t.Errorf("no release: expected nothing, got (%v, %v)", got, err)
	}

	api.Release = Release{Version: "4.1"}
	got, err := api.PendingReleaseSubscriptions(bg())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].GuildID != "behind" || got[1].GuildID != "never" {
		t.Errorf("unexpected pending guilds: %+v", got)
	}

	mockStore.ReleaseError = errors.New("boom")
	if _, err := api.PendingReleaseSubscriptions(bg()); err == nil {
		t.Error("expected an error")
	}
}
