//go:build integration

package store

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReleaseChannel_UnknownGuildAndDefaultAreOff(t *testing.T) {
	cleanDB(t)
	ctx := context.Background()
	s := newTestStore(t)
	seedGuild(t, "guild-1")

	for _, guild := range []string{"guild-1", "missing"} {
		got, err := s.GetReleaseChannel(ctx, guild)
		require.NoError(t, err)
		assert.Empty(t, got)
	}
	subs, err := s.ListReleaseSubscriptions(ctx)
	require.NoError(t, err)
	assert.Empty(t, subs)
}

func TestSetReleaseChannel_Lifecycle(t *testing.T) {
	cleanDB(t)
	ctx := context.Background()
	s := newTestStore(t)
	want := func(channel, version string) {
		t.Helper()
		subs, err := s.ListReleaseSubscriptions(ctx)
		require.NoError(t, err)
		assert.Equal(t, []ReleaseSubscription{{GuildID: "guild-1", ChannelID: channel, LastAnnouncedVersion: version}}, subs)
	}

	// Creates the guild row and records the running version.
	require.NoError(t, s.SetReleaseChannel(ctx, "guild-1", "chan-1", "4.1"))
	want("chan-1", "4.1")

	// Moving the channel must not hide a release that is still to be announced.
	require.NoError(t, s.SetReleaseChannel(ctx, "guild-1", "chan-2", "4.2"))
	want("chan-2", "4.1")

	require.NoError(t, s.MarkReleaseAnnounced(ctx, "guild-1", "4.2"))
	want("chan-2", "4.2")

	require.NoError(t, s.SetReleaseChannel(ctx, "guild-1", "", "4.3"))
	subs, err := s.ListReleaseSubscriptions(ctx)
	require.NoError(t, err)
	assert.Empty(t, subs)

	// Turning it back on skips releases missed while it was off.
	require.NoError(t, s.SetReleaseChannel(ctx, "guild-1", "chan-3", "4.5"))
	want("chan-3", "4.5")
	got, err := s.GetReleaseChannel(ctx, "guild-1")
	require.NoError(t, err)
	assert.Equal(t, "chan-3", got)
}

func TestSetReleaseChannel_ExistingGuildRow(t *testing.T) {
	cleanDB(t)
	ctx := context.Background()
	s := newTestStore(t)
	seedGuild(t, "guild-1")

	require.NoError(t, s.SetReleaseChannel(ctx, "guild-1", "chan-1", "4.1"))
	subs, err := s.ListReleaseSubscriptions(ctx)
	require.NoError(t, err)
	assert.Equal(t, []ReleaseSubscription{{GuildID: "guild-1", ChannelID: "chan-1", LastAnnouncedVersion: "4.1"}}, subs)
}
