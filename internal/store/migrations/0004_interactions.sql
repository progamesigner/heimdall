CREATE TABLE huginn_interactions (
    local_id TEXT PRIMARY KEY,
    remote_id TEXT NOT NULL UNIQUE,
    resident TEXT NOT NULL,
    destination TEXT NOT NULL
);
