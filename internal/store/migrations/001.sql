SET LOCAL lock_timeout = '3s';

ALTER TABLE schema_version ADD COLUMN migration INTEGER NOT NULL DEFAULT 0;
