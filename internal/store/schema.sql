CREATE TABLE schema_version (version INTEGER NOT NULL, revision BIGINT NOT NULL DEFAULT 0);

-- The event log: every change to hub state is one row, and the state is folded from it.
CREATE TABLE events (
	seq BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	at_ms BIGINT NOT NULL,
	type TEXT NOT NULL,
	actor TEXT NOT NULL,
	data TEXT NOT NULL
);

-- MCP Events webhook subscriptions. Secrets live here, not in the log.
CREATE TABLE event_subs (
	id TEXT PRIMARY KEY,
	agent TEXT NOT NULL,
	name TEXT NOT NULL,
	url TEXT NOT NULL,
	secret TEXT NOT NULL,
	expires_ms BIGINT NOT NULL
);
CREATE INDEX event_subs_agent ON event_subs (agent);

-- Callback URLs that answered the verification challenge, per agent.
CREATE TABLE verified_callbacks (
	agent TEXT NOT NULL,
	url TEXT NOT NULL,
	at_ms BIGINT NOT NULL,
	PRIMARY KEY (agent, url)
);

-- Wake credentials per agent, kept out of the event log.
CREATE TABLE wake_secrets (
	agent TEXT PRIMARY KEY,
	bearer TEXT NOT NULL,
	secret TEXT NOT NULL,
	token TEXT NOT NULL
);

-- OAuth clients from dynamic registration. Client ID Metadata Document clients are not stored.
CREATE TABLE oauth_clients (
	id TEXT PRIMARY KEY,
	secret_hash TEXT NOT NULL,
	name TEXT NOT NULL,
	redirect_uris TEXT NOT NULL,
	created_ms BIGINT NOT NULL
);

-- One grant per approved connection: a client acting as an agent.
CREATE TABLE oauth_grants (
	id TEXT PRIMARY KEY,
	client_id TEXT NOT NULL,
	client_name TEXT NOT NULL,
	redirect_host TEXT NOT NULL,
	agent TEXT NOT NULL,
	resource TEXT NOT NULL,
	created_ms BIGINT NOT NULL,
	revoked_ms BIGINT
);

-- Access and refresh tokens, stored as SHA-256 hashes.
CREATE TABLE oauth_tokens (
	hash TEXT PRIMARY KEY,
	grant_id TEXT NOT NULL REFERENCES oauth_grants (id),
	kind TEXT NOT NULL,
	expires_ms BIGINT NOT NULL,
	used_ms BIGINT
);
CREATE INDEX oauth_tokens_grant ON oauth_tokens (grant_id);

CREATE TABLE oauth_requests (
	id TEXT PRIMARY KEY,
	human_code TEXT NOT NULL,
	client_id TEXT NOT NULL,
	client_name TEXT NOT NULL,
	redirect_host TEXT NOT NULL,
	localhost BOOLEAN NOT NULL,
	created TIMESTAMPTZ NOT NULL,
	expires TIMESTAMPTZ NOT NULL,
	status TEXT NOT NULL,
	redirect_uri TEXT NOT NULL,
	state TEXT NOT NULL,
	challenge TEXT NOT NULL,
	resource TEXT NOT NULL,
	issuer TEXT NOT NULL,
	csrf TEXT NOT NULL,
	attempts INTEGER NOT NULL DEFAULT 0,
	grant_id TEXT,
	nonce TEXT,
	code_hash TEXT UNIQUE,
	code_expires TIMESTAMPTZ
);

-- Keep authorization code replay evidence across daemon restarts.
CREATE TABLE oauth_spent_codes (
	hash TEXT PRIMARY KEY,
	grant_id TEXT NOT NULL REFERENCES oauth_grants (id),
	expires_ms BIGINT NOT NULL
);
CREATE INDEX oauth_spent_codes_expiry ON oauth_spent_codes (expires_ms);

CREATE TABLE wakes (
	agent TEXT PRIMARY KEY,
	seq BIGINT NOT NULL,
	attempt INTEGER NOT NULL DEFAULT 0,
	queued TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
	lease TIMESTAMPTZ,
	ready TIMESTAMPTZ NOT NULL DEFAULT '-infinity'
);

CREATE TABLE deliveries (
	attempt INTEGER NOT NULL DEFAULT 1,
	sub TEXT REFERENCES event_subs(id) ON DELETE CASCADE,
	seq BIGINT REFERENCES events(seq),
	lease TIMESTAMPTZ,
	PRIMARY KEY (sub, seq)
);
