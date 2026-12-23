ALTER TABLE guilds
    DROP COLUMN IF EXISTS last_announced_version,
    DROP COLUMN IF EXISTS release_channel_id;
