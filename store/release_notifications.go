package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// ReleaseSubscription is a guild that gets release notes posted to ChannelID.
type ReleaseSubscription struct {
	GuildID              string
	ChannelID            string
	LastAnnouncedVersion string // empty if nothing was announced yet
}

// GetReleaseChannel returns the guild's release notes channel, or "" if it has none.
func (s *PostgresStore) GetReleaseChannel(ctx context.Context, guildID string) (string, error) {
	var channelID string
	err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(release_channel_id, '') FROM guilds WHERE guild_id = $1`, guildID).Scan(&channelID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("GetReleaseChannel: %w", err)
	}
	return channelID, nil
}

// SetReleaseChannel sets the guild's release notes channel, or turns release
// notes off when channelID is "". Turning them on records currentVersion as
// announced, so the first post is for the next release. Changing the channel
// keeps the recorded version.
func (s *PostgresStore) SetReleaseChannel(ctx context.Context, guildID, channelID, currentVersion string) error {
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO guilds (guild_id, release_channel_id, last_announced_version)
		VALUES ($1, NULLIF($2, ''), NULLIF($3, ''))
		ON CONFLICT (guild_id) DO UPDATE SET
			last_announced_version = CASE
				WHEN guilds.release_channel_id IS NULL THEN EXCLUDED.last_announced_version
				ELSE guilds.last_announced_version
			END,
			release_channel_id = EXCLUDED.release_channel_id
	`, guildID, channelID, currentVersion); err != nil {
		return fmt.Errorf("SetReleaseChannel: %w", err)
	}
	return nil
}

// ListReleaseSubscriptions returns every guild that has release notes turned on.
func (s *PostgresStore) ListReleaseSubscriptions(ctx context.Context) ([]ReleaseSubscription, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT guild_id, release_channel_id, COALESCE(last_announced_version, '')
		FROM guilds
		WHERE release_channel_id IS NOT NULL
		ORDER BY guild_id`)
	if err != nil {
		return nil, fmt.Errorf("ListReleaseSubscriptions: %w", err)
	}
	subs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[ReleaseSubscription])
	if err != nil {
		return nil, fmt.Errorf("ListReleaseSubscriptions: %w", err)
	}
	return subs, nil
}

// MarkReleaseAnnounced records version as the last one announced to the guild.
func (s *PostgresStore) MarkReleaseAnnounced(ctx context.Context, guildID, version string) error {
	if _, err := s.pool.Exec(ctx,
		`UPDATE guilds SET last_announced_version = $2 WHERE guild_id = $1`, guildID, version); err != nil {
		return fmt.Errorf("MarkReleaseAnnounced: %w", err)
	}
	return nil
}
