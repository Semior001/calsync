-- the fingerprint of the filters the last successful sync applied; '' is
-- no rules and no hides, so existing mappings keep their feed state
ALTER TABLE mappings ADD COLUMN filters_hash TEXT NOT NULL DEFAULT '';

CREATE TABLE filter_rules (
    id         TEXT PRIMARY KEY,
    mapping_id TEXT NOT NULL REFERENCES mappings(id) ON DELETE CASCADE,
    name       TEXT NOT NULL,
    enabled    BOOLEAN NOT NULL,
    match      TEXT NOT NULL,
    conditions TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL
);

CREATE INDEX filter_rules_mapping_id ON filter_rules(mapping_id);

-- key is the filter.Hide key, gcal.OriginalStart of one occurrence; ''
-- hides the whole series or single event
CREATE TABLE event_hides (
    mapping_id TEXT NOT NULL REFERENCES mappings(id) ON DELETE CASCADE,
    uid        TEXT NOT NULL,
    key        TEXT NOT NULL,
    PRIMARY KEY (mapping_id, uid, key)
);
