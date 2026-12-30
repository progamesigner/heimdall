SET LOCAL lock_timeout = '3s';

-- Freeze the v0.2.0 column lists before adding the typed columns.
ALTER TABLE events RENAME TO event;
ALTER TABLE event_subs RENAME TO event_sub;
ALTER TABLE verified_callbacks RENAME TO verified_callback;
ALTER TABLE wake_secrets RENAME TO wake_secret;
ALTER TABLE oauth_clients RENAME TO oauth_client;
ALTER TABLE oauth_grants RENAME TO oauth_grant;
ALTER TABLE oauth_tokens RENAME TO oauth_token;
ALTER TABLE oauth_requests RENAME TO oauth_request;
ALTER TABLE oauth_spent_codes RENAME TO oauth_spent_code;
ALTER TABLE wakes RENAME TO wake;
ALTER TABLE deliveries RENAME TO delivery;

CREATE VIEW events AS SELECT * FROM event;
CREATE VIEW event_subs AS SELECT * FROM event_sub;
CREATE VIEW verified_callbacks AS SELECT * FROM verified_callback;
CREATE VIEW wake_secrets AS SELECT * FROM wake_secret;
CREATE VIEW oauth_clients AS SELECT * FROM oauth_client;
CREATE VIEW oauth_grants AS SELECT * FROM oauth_grant;
CREATE VIEW oauth_tokens AS SELECT * FROM oauth_token;
CREATE VIEW oauth_requests AS SELECT * FROM oauth_request;
CREATE VIEW oauth_spent_codes AS SELECT * FROM oauth_spent_code;
CREATE VIEW wakes AS SELECT * FROM wake;
CREATE VIEW deliveries AS SELECT * FROM delivery;

ALTER TABLE oauth_request RENAME COLUMN created TO created_at;
ALTER TABLE event RENAME COLUMN data TO data_text;
ALTER TABLE oauth_client RENAME COLUMN redirect_uris TO redirect_uris_text;
ALTER TABLE event ADD COLUMN created_at timestamptz, ADD COLUMN data jsonb;
ALTER TABLE oauth_client ADD COLUMN created_at timestamptz, ADD COLUMN redirect_uris jsonb;
ALTER TABLE verified_callback ADD COLUMN verified_at timestamptz;
ALTER TABLE event_sub ADD COLUMN expires_at timestamptz;
ALTER TABLE oauth_grant ADD COLUMN created_at timestamptz, ADD COLUMN revoked_at timestamptz;
ALTER TABLE oauth_token ADD COLUMN expires_at timestamptz, ADD COLUMN used_at timestamptz;
ALTER TABLE oauth_spent_code ADD COLUMN expires_at timestamptz;

UPDATE event SET created_at=to_timestamp(at_ms/1000.0), data=data_text::jsonb;
UPDATE oauth_client SET created_at=to_timestamp(created_ms/1000.0), redirect_uris=redirect_uris_text::jsonb;
UPDATE verified_callback SET verified_at=to_timestamp(at_ms/1000.0);
UPDATE event_sub SET expires_at=to_timestamp(expires_ms/1000.0);
UPDATE oauth_grant SET created_at=to_timestamp(created_ms/1000.0), revoked_at=to_timestamp(revoked_ms/1000.0);
UPDATE oauth_token SET expires_at=to_timestamp(expires_ms/1000.0), used_at=to_timestamp(used_ms/1000.0);
UPDATE oauth_spent_code SET expires_at=to_timestamp(expires_ms/1000.0);

ALTER TABLE event ALTER COLUMN created_at SET NOT NULL, ALTER COLUMN data SET NOT NULL;
ALTER TABLE oauth_client ALTER COLUMN created_at SET NOT NULL, ALTER COLUMN redirect_uris SET NOT NULL;
ALTER TABLE verified_callback ALTER COLUMN verified_at SET NOT NULL;
ALTER TABLE event_sub ALTER COLUMN expires_at SET NOT NULL;
ALTER TABLE oauth_grant ALTER COLUMN created_at SET NOT NULL;
ALTER TABLE oauth_token ALTER COLUMN expires_at SET NOT NULL, ADD CHECK (kind IN ('access','refresh'));
ALTER TABLE oauth_spent_code ALTER COLUMN expires_at SET NOT NULL;
CREATE INDEX oauth_spent_code_expires_at ON oauth_spent_code (expires_at);
CREATE INDEX oauth_spent_code_grant ON oauth_spent_code (grant_id);

-- Approval updates the request before inserting its grant in the same transaction.
ALTER TABLE oauth_request ADD CHECK (status IN ('pending','approved','denied')),
    ADD CHECK (attempts >= 0),
    ADD FOREIGN KEY (grant_id) REFERENCES oauth_grant(id) ON DELETE RESTRICT DEFERRABLE INITIALLY DEFERRED;
CREATE INDEX oauth_request_grant ON oauth_request (grant_id);
ALTER TABLE wake ADD CHECK (attempt >= 0),
    ADD FOREIGN KEY (seq) REFERENCES event(seq) ON DELETE RESTRICT;
CREATE INDEX wake_seq ON wake (seq);
ALTER TABLE delivery ADD CHECK (attempt >= 1);
CREATE INDEX delivery_seq ON delivery (seq);

COMMENT ON COLUMN oauth_request.grant_id IS 'NULL until approval';
COMMENT ON COLUMN oauth_request.nonce IS 'NULL until approval generates the code nonce';
COMMENT ON COLUMN oauth_request.code_hash IS 'NULL until the first authorization redirect';
COMMENT ON COLUMN oauth_request.code_expires IS 'NULL until a code is issued';
COMMENT ON COLUMN oauth_grant.revoked_at IS 'NULL while the grant is active';
COMMENT ON COLUMN oauth_token.used_at IS 'NULL for access tokens and unspent refresh tokens';
COMMENT ON COLUMN wake.lease IS 'NULL when no worker has claimed the wake';
COMMENT ON COLUMN delivery.lease IS 'NULL before the first delivery claim';

CREATE FUNCTION touch_updated_at() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.updated_at := clock_timestamp();
    RETURN NEW;
END $$;

-- For rows without a known creation time, record when tracking began.
DO $$
DECLARE
    name text;
BEGIN
    FOREACH name IN ARRAY ARRAY['schema_version','event','event_sub','verified_callback','wake_secret',
        'oauth_client','oauth_grant','oauth_token','oauth_request','oauth_spent_code','wake','delivery']
    LOOP
        IF name NOT IN ('event','oauth_client','oauth_grant','oauth_request') THEN
            EXECUTE format('ALTER TABLE %I ADD COLUMN created_at timestamptz NOT NULL DEFAULT now()', name);
        END IF;
        EXECUTE format('ALTER TABLE %I ADD COLUMN updated_at timestamptz NOT NULL DEFAULT now()', name);
        EXECUTE format('CREATE TRIGGER touch BEFORE UPDATE ON %I FOR EACH ROW EXECUTE FUNCTION touch_updated_at()', name);
    END LOOP;
END $$;

-- Mirror writes from both binaries until all v0.2.0 processes have drained.
CREATE FUNCTION sync_legacy_columns() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_TABLE_NAME IN ('event','verified_callback') THEN
        IF TG_TABLE_NAME = 'event' THEN
            NEW.created_at := coalesce(NEW.created_at, to_timestamp(NEW.at_ms/1000.0));
            NEW.at_ms := floor(extract(epoch FROM NEW.created_at)*1000);
            NEW.data := coalesce(NEW.data, NEW.data_text::jsonb);
            NEW.data_text := coalesce(NEW.data_text, NEW.data::text);
        ELSIF NEW.at_ms IS DISTINCT FROM OLD.at_ms THEN
            NEW.verified_at := to_timestamp(NEW.at_ms/1000.0);
        ELSE
            NEW.at_ms := floor(extract(epoch FROM NEW.verified_at)*1000);
        END IF;
    ELSIF TG_TABLE_NAME IN ('oauth_client','oauth_grant') THEN
        NEW.created_at := coalesce(NEW.created_at, to_timestamp(NEW.created_ms/1000.0));
        NEW.created_ms := floor(extract(epoch FROM NEW.created_at)*1000);
        IF TG_TABLE_NAME = 'oauth_client' THEN
            NEW.redirect_uris := coalesce(NEW.redirect_uris, NEW.redirect_uris_text::jsonb);
            NEW.redirect_uris_text := coalesce(NEW.redirect_uris_text, NEW.redirect_uris::text);
        ELSIF NEW.revoked_ms IS DISTINCT FROM OLD.revoked_ms THEN
            NEW.revoked_at := to_timestamp(NEW.revoked_ms/1000.0);
        ELSE
            NEW.revoked_ms := floor(extract(epoch FROM NEW.revoked_at)*1000);
        END IF;
    ELSE
        IF NEW.expires_ms IS DISTINCT FROM OLD.expires_ms THEN
            NEW.expires_at := to_timestamp(NEW.expires_ms/1000.0);
        ELSE
            NEW.expires_ms := floor(extract(epoch FROM NEW.expires_at)*1000);
        END IF;
        IF TG_TABLE_NAME = 'oauth_token' THEN
            IF NEW.used_ms IS DISTINCT FROM OLD.used_ms THEN
                NEW.used_at := to_timestamp(NEW.used_ms/1000.0);
            ELSE
                NEW.used_ms := floor(extract(epoch FROM NEW.used_at)*1000);
            END IF;
        END IF;
    END IF;
    RETURN NEW;
END $$;

CREATE TRIGGER mirror BEFORE INSERT ON event FOR EACH ROW EXECUTE FUNCTION sync_legacy_columns();
CREATE TRIGGER mirror BEFORE INSERT ON oauth_client FOR EACH ROW EXECUTE FUNCTION sync_legacy_columns();
CREATE TRIGGER mirror BEFORE INSERT ON oauth_spent_code FOR EACH ROW EXECUTE FUNCTION sync_legacy_columns();
CREATE TRIGGER mirror BEFORE INSERT OR UPDATE ON verified_callback FOR EACH ROW EXECUTE FUNCTION sync_legacy_columns();
CREATE TRIGGER mirror BEFORE INSERT OR UPDATE ON event_sub FOR EACH ROW EXECUTE FUNCTION sync_legacy_columns();
CREATE TRIGGER mirror BEFORE INSERT OR UPDATE ON oauth_grant FOR EACH ROW EXECUTE FUNCTION sync_legacy_columns();
CREATE TRIGGER mirror BEFORE INSERT OR UPDATE ON oauth_token FOR EACH ROW EXECUTE FUNCTION sync_legacy_columns();
