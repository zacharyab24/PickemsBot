-- Release notes are opt-in: a NULL channel means the guild gets none.
ALTER TABLE guilds
    ADD COLUMN release_channel_id     TEXT,
    ADD COLUMN last_announced_version TEXT;
