-- NULL preserves legacy tools. An empty JSON list grants no optional tools.
ALTER TABLE oauth_grants ADD COLUMN tools TEXT;
