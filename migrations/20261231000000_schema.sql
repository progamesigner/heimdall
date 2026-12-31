-- migrate:up
CREATE FUNCTION touch_updated_at() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    NEW.updated_at := clock_timestamp();
    RETURN NEW;
END $$;

CREATE TABLE delivery (
    attempt integer DEFAULT 1 CONSTRAINT deliveries_attempt_not_null NOT NULL,
    sub text CONSTRAINT deliveries_sub_not_null NOT NULL,
    seq bigint CONSTRAINT deliveries_seq_not_null NOT NULL,
    lease timestamptz,
    created_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT delivery_attempt_check CHECK ((attempt >= 1))
);

COMMENT ON COLUMN delivery.lease IS 'NULL before the first delivery claim';

CREATE TABLE event (
    seq bigint CONSTRAINT events_seq_not_null NOT NULL,
    type text CONSTRAINT events_type_not_null NOT NULL,
    actor text CONSTRAINT events_actor_not_null NOT NULL,
    created_at timestamptz NOT NULL,
    data jsonb NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL
);

CREATE TABLE event_sub (
    id text CONSTRAINT event_subs_id_not_null NOT NULL,
    agent text CONSTRAINT event_subs_agent_not_null NOT NULL,
    name text CONSTRAINT event_subs_name_not_null NOT NULL,
    url text CONSTRAINT event_subs_url_not_null NOT NULL,
    secret text CONSTRAINT event_subs_secret_not_null NOT NULL,
    expires_at timestamptz NOT NULL,
    created_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL
);

ALTER TABLE event ALTER COLUMN seq ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME events_seq_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);

CREATE TABLE oauth_client (
    id text CONSTRAINT oauth_clients_id_not_null NOT NULL,
    secret_hash text CONSTRAINT oauth_clients_secret_hash_not_null NOT NULL,
    name text CONSTRAINT oauth_clients_name_not_null NOT NULL,
    created_at timestamptz NOT NULL,
    redirect_uris jsonb NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL
);

CREATE TABLE oauth_grant (
    id text CONSTRAINT oauth_grants_id_not_null NOT NULL,
    client_id text CONSTRAINT oauth_grants_client_id_not_null NOT NULL,
    client_name text CONSTRAINT oauth_grants_client_name_not_null NOT NULL,
    redirect_host text CONSTRAINT oauth_grants_redirect_host_not_null NOT NULL,
    agent text CONSTRAINT oauth_grants_agent_not_null NOT NULL,
    resource text CONSTRAINT oauth_grants_resource_not_null NOT NULL,
    created_at timestamptz NOT NULL,
    revoked_at timestamptz,
    updated_at timestamptz DEFAULT now() NOT NULL
);

COMMENT ON COLUMN oauth_grant.revoked_at IS 'NULL while the grant is active';

CREATE TABLE oauth_request (
    id text CONSTRAINT oauth_requests_id_not_null NOT NULL,
    human_code text CONSTRAINT oauth_requests_human_code_not_null NOT NULL,
    client_id text CONSTRAINT oauth_requests_client_id_not_null NOT NULL,
    client_name text CONSTRAINT oauth_requests_client_name_not_null NOT NULL,
    redirect_host text CONSTRAINT oauth_requests_redirect_host_not_null NOT NULL,
    localhost boolean CONSTRAINT oauth_requests_localhost_not_null NOT NULL,
    created_at timestamptz CONSTRAINT oauth_requests_created_not_null NOT NULL,
    expires timestamptz CONSTRAINT oauth_requests_expires_not_null NOT NULL,
    status text CONSTRAINT oauth_requests_status_not_null NOT NULL,
    redirect_uri text CONSTRAINT oauth_requests_redirect_uri_not_null NOT NULL,
    state text CONSTRAINT oauth_requests_state_not_null NOT NULL,
    challenge text CONSTRAINT oauth_requests_challenge_not_null NOT NULL,
    resource text CONSTRAINT oauth_requests_resource_not_null NOT NULL,
    issuer text CONSTRAINT oauth_requests_issuer_not_null NOT NULL,
    csrf text CONSTRAINT oauth_requests_csrf_not_null NOT NULL,
    attempts integer DEFAULT 0 CONSTRAINT oauth_requests_attempts_not_null NOT NULL,
    grant_id text,
    nonce text,
    code_hash text,
    code_expires timestamptz,
    updated_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT oauth_request_attempts_check CHECK ((attempts >= 0)),
    CONSTRAINT oauth_request_status_check CHECK ((status = ANY (ARRAY['pending'::text, 'approved'::text, 'denied'::text])))
);

COMMENT ON COLUMN oauth_request.grant_id IS 'NULL until approval';

COMMENT ON COLUMN oauth_request.nonce IS 'NULL until approval generates the code nonce';

COMMENT ON COLUMN oauth_request.code_hash IS 'NULL until the first authorization redirect';

COMMENT ON COLUMN oauth_request.code_expires IS 'NULL until a code is issued';

CREATE TABLE oauth_spent_code (
    hash text CONSTRAINT oauth_spent_codes_hash_not_null NOT NULL,
    grant_id text CONSTRAINT oauth_spent_codes_grant_id_not_null NOT NULL,
    expires_at timestamptz NOT NULL,
    created_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL
);

CREATE TABLE oauth_token (
    hash text CONSTRAINT oauth_tokens_hash_not_null NOT NULL,
    grant_id text CONSTRAINT oauth_tokens_grant_id_not_null NOT NULL,
    kind text CONSTRAINT oauth_tokens_kind_not_null NOT NULL,
    expires_at timestamptz NOT NULL,
    used_at timestamptz,
    created_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT oauth_token_kind_check CHECK ((kind = ANY (ARRAY['access'::text, 'refresh'::text])))
);

COMMENT ON COLUMN oauth_token.used_at IS 'NULL for access tokens and unspent refresh tokens';

CREATE TABLE schema_version (
    version integer NOT NULL,
    revision bigint DEFAULT 0 NOT NULL,
    migration integer DEFAULT 0 NOT NULL,
    created_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL
);

CREATE TABLE verified_callback (
    agent text CONSTRAINT verified_callbacks_agent_not_null NOT NULL,
    url text CONSTRAINT verified_callbacks_url_not_null NOT NULL,
    verified_at timestamptz NOT NULL,
    created_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL
);

CREATE TABLE wake (
    agent text CONSTRAINT wakes_agent_not_null NOT NULL,
    seq bigint CONSTRAINT wakes_seq_not_null NOT NULL,
    attempt integer DEFAULT 0 CONSTRAINT wakes_attempt_not_null NOT NULL,
    queued timestamptz DEFAULT clock_timestamp() CONSTRAINT wakes_queued_not_null NOT NULL,
    lease timestamptz,
    ready timestamptz DEFAULT '-infinity'::timestamptz CONSTRAINT wakes_ready_not_null NOT NULL,
    created_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT wake_attempt_check CHECK ((attempt >= 0))
);

COMMENT ON COLUMN wake.lease IS 'NULL when no worker has claimed the wake';

CREATE TABLE wake_secret (
    agent text CONSTRAINT wake_secrets_agent_not_null NOT NULL,
    bearer text CONSTRAINT wake_secrets_bearer_not_null NOT NULL,
    secret text CONSTRAINT wake_secrets_secret_not_null NOT NULL,
    token text CONSTRAINT wake_secrets_token_not_null NOT NULL,
    created_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL
);

ALTER TABLE ONLY delivery
    ADD CONSTRAINT deliveries_pkey PRIMARY KEY (sub, seq);

ALTER TABLE ONLY event_sub
    ADD CONSTRAINT event_subs_pkey PRIMARY KEY (id);

ALTER TABLE ONLY event
    ADD CONSTRAINT events_pkey PRIMARY KEY (seq);

ALTER TABLE ONLY oauth_client
    ADD CONSTRAINT oauth_clients_pkey PRIMARY KEY (id);

ALTER TABLE ONLY oauth_grant
    ADD CONSTRAINT oauth_grants_pkey PRIMARY KEY (id);

ALTER TABLE ONLY oauth_request
    ADD CONSTRAINT oauth_requests_code_hash_key UNIQUE (code_hash);

ALTER TABLE ONLY oauth_request
    ADD CONSTRAINT oauth_requests_pkey PRIMARY KEY (id);

ALTER TABLE ONLY oauth_spent_code
    ADD CONSTRAINT oauth_spent_codes_pkey PRIMARY KEY (hash);

ALTER TABLE ONLY oauth_token
    ADD CONSTRAINT oauth_tokens_pkey PRIMARY KEY (hash);

ALTER TABLE ONLY verified_callback
    ADD CONSTRAINT verified_callbacks_pkey PRIMARY KEY (agent, url);

ALTER TABLE ONLY wake_secret
    ADD CONSTRAINT wake_secrets_pkey PRIMARY KEY (agent);

ALTER TABLE ONLY wake
    ADD CONSTRAINT wakes_pkey PRIMARY KEY (agent);

CREATE INDEX delivery_seq ON delivery USING btree (seq);

CREATE INDEX event_subs_agent ON event_sub USING btree (agent);

CREATE INDEX oauth_request_grant ON oauth_request USING btree (grant_id);

CREATE INDEX oauth_spent_code_expires_at ON oauth_spent_code USING btree (expires_at);

CREATE INDEX oauth_spent_code_grant ON oauth_spent_code USING btree (grant_id);

CREATE INDEX oauth_tokens_grant ON oauth_token USING btree (grant_id);

CREATE INDEX wake_seq ON wake USING btree (seq);

CREATE TRIGGER touch BEFORE UPDATE ON delivery FOR EACH ROW EXECUTE FUNCTION touch_updated_at();

CREATE TRIGGER touch BEFORE UPDATE ON event FOR EACH ROW EXECUTE FUNCTION touch_updated_at();

CREATE TRIGGER touch BEFORE UPDATE ON event_sub FOR EACH ROW EXECUTE FUNCTION touch_updated_at();

CREATE TRIGGER touch BEFORE UPDATE ON oauth_client FOR EACH ROW EXECUTE FUNCTION touch_updated_at();

CREATE TRIGGER touch BEFORE UPDATE ON oauth_grant FOR EACH ROW EXECUTE FUNCTION touch_updated_at();

CREATE TRIGGER touch BEFORE UPDATE ON oauth_request FOR EACH ROW EXECUTE FUNCTION touch_updated_at();

CREATE TRIGGER touch BEFORE UPDATE ON oauth_spent_code FOR EACH ROW EXECUTE FUNCTION touch_updated_at();

CREATE TRIGGER touch BEFORE UPDATE ON oauth_token FOR EACH ROW EXECUTE FUNCTION touch_updated_at();

CREATE TRIGGER touch BEFORE UPDATE ON schema_version FOR EACH ROW EXECUTE FUNCTION touch_updated_at();

CREATE TRIGGER touch BEFORE UPDATE ON verified_callback FOR EACH ROW EXECUTE FUNCTION touch_updated_at();

CREATE TRIGGER touch BEFORE UPDATE ON wake FOR EACH ROW EXECUTE FUNCTION touch_updated_at();

CREATE TRIGGER touch BEFORE UPDATE ON wake_secret FOR EACH ROW EXECUTE FUNCTION touch_updated_at();

ALTER TABLE ONLY delivery
    ADD CONSTRAINT deliveries_seq_fkey FOREIGN KEY (seq) REFERENCES event(seq);

ALTER TABLE ONLY delivery
    ADD CONSTRAINT deliveries_sub_fkey FOREIGN KEY (sub) REFERENCES event_sub(id) ON DELETE CASCADE;

ALTER TABLE ONLY oauth_request
    ADD CONSTRAINT oauth_request_grant_id_fkey FOREIGN KEY (grant_id) REFERENCES oauth_grant(id) ON DELETE RESTRICT DEFERRABLE INITIALLY DEFERRED;

ALTER TABLE ONLY oauth_spent_code
    ADD CONSTRAINT oauth_spent_codes_grant_id_fkey FOREIGN KEY (grant_id) REFERENCES oauth_grant(id);

ALTER TABLE ONLY oauth_token
    ADD CONSTRAINT oauth_tokens_grant_id_fkey FOREIGN KEY (grant_id) REFERENCES oauth_grant(id);

ALTER TABLE ONLY wake
    ADD CONSTRAINT wake_seq_fkey FOREIGN KEY (seq) REFERENCES event(seq) ON DELETE RESTRICT;

INSERT INTO schema_version (version, migration) VALUES (2, 3);

-- migrate:down
DROP TABLE delivery, event_sub, wake, wake_secret, verified_callback, event,
    oauth_request, oauth_spent_code, oauth_token, oauth_grant, oauth_client, schema_version;
DROP FUNCTION touch_updated_at();
