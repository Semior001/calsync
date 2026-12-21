-- key is the filter.Detail key, gcal.OriginalStart of one occurrence; ''
-- is the detail of the whole series or single event
CREATE TABLE event_details (
    mapping_id  TEXT NOT NULL REFERENCES mappings(id) ON DELETE CASCADE,
    uid         TEXT NOT NULL,
    key         TEXT NOT NULL,
    summary     TEXT NOT NULL,
    description TEXT NOT NULL,
    location    TEXT NOT NULL,
    PRIMARY KEY (mapping_id, uid, key)
);
