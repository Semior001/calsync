ALTER TABLE mappings ADD COLUMN note TEXT NOT NULL DEFAULT '';

-- earlier versions kept the note of a successful sync in last_error
UPDATE mappings SET note = last_error, last_error = ''
WHERE last_error LIKE '% events skipped: UID already in calendar'
   OR last_error LIKE '% events skipped: rejected by Google';
