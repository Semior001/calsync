-- copies are now imported under a hashed iCalUID, so every mapping needs one
-- full sync to replace its copies; clearing only content_hash is not enough,
-- since a feed that answers 304 to etag or last_modified ends the sync first
UPDATE mappings SET etag = '', last_modified = '', content_hash = '';
