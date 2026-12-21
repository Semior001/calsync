-- the calendar time zone sync last read from Google; '' before the first
-- successful sync
ALTER TABLE mappings ADD COLUMN calendar_tz TEXT NOT NULL DEFAULT '';

-- the feed body sync last fetched, for the week view; only sync writes it
CREATE TABLE feed_bodies (
    mapping_id TEXT PRIMARY KEY REFERENCES mappings(id) ON DELETE CASCADE,
    hash       TEXT NOT NULL,
    body       BLOB NOT NULL -- gzip of the fetched ICS body
);

-- feeds with validators would answer 304 forever and never store a body;
-- content_hash stays, so the next 200 imports nothing
UPDATE mappings SET etag = '', last_modified = '';
