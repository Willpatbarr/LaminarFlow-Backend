-- When a feed was first read, which is when its repository began to be followed. The first
-- read takes one page, so older pull requests turn up later, whenever someone comments on
-- them. What happened to one before this time is history, not news.

-- +migrate Up

ALTER TABLE github_feed ADD COLUMN first_read_at timestamptz NOT NULL DEFAULT now();

-- +migrate Down

ALTER TABLE github_feed DROP COLUMN first_read_at;
