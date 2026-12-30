SET LOCAL lock_timeout = '3s';

-- Deploy only after migration 002's build has replaced every v0.2.0 process.
DROP VIEW events, event_subs, verified_callbacks, wake_secrets, oauth_clients, oauth_grants,
    oauth_tokens, oauth_requests, oauth_spent_codes, wakes, deliveries;

DROP TRIGGER mirror ON event;
DROP TRIGGER mirror ON oauth_client;
DROP TRIGGER mirror ON oauth_spent_code;
DROP TRIGGER mirror ON verified_callback;
DROP TRIGGER mirror ON event_sub;
DROP TRIGGER mirror ON oauth_grant;
DROP TRIGGER mirror ON oauth_token;
DROP FUNCTION sync_legacy_columns();

ALTER TABLE event DROP COLUMN at_ms, DROP COLUMN data_text;
ALTER TABLE verified_callback DROP COLUMN at_ms;
ALTER TABLE event_sub DROP COLUMN expires_ms;
ALTER TABLE oauth_client DROP COLUMN created_ms, DROP COLUMN redirect_uris_text;
ALTER TABLE oauth_grant DROP COLUMN created_ms, DROP COLUMN revoked_ms;
ALTER TABLE oauth_token DROP COLUMN expires_ms, DROP COLUMN used_ms;
ALTER TABLE oauth_spent_code DROP COLUMN expires_ms;

UPDATE schema_version SET version=2;
