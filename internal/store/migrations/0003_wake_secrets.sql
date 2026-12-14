-- Wake credentials per resident, moved out of the event log so the log never holds them.
CREATE TABLE wake_secrets (
	resident TEXT PRIMARY KEY,
	bearer TEXT NOT NULL DEFAULT '',
	secret TEXT NOT NULL DEFAULT '',
	token TEXT NOT NULL DEFAULT ''
);

-- Each resident's latest wake config wins, because rows are inserted in log order.
INSERT OR REPLACE INTO wake_secrets (resident, bearer, secret, token)
SELECT json_extract(data, '$.id'),
	COALESCE(json_extract(data, '$.wake.bearer'), ''),
	COALESCE(json_extract(data, '$.wake.secret'), ''),
	COALESCE(json_extract(data, '$.wake.token'), '')
FROM events
WHERE type IN ('resident.added', 'resident.updated') AND json_type(data, '$.wake') = 'object'
ORDER BY seq;

-- Residents whose last added or removed event is a removal keep no secrets.
DELETE FROM wake_secrets WHERE resident IN (
	SELECT json_extract(data, '$.id') FROM events r
	WHERE r.type = 'resident.removed' AND NOT EXISTS (
		SELECT 1 FROM events a
		WHERE a.type = 'resident.added' AND a.seq > r.seq AND json_extract(a.data, '$.id') = json_extract(r.data, '$.id')
	)
);

UPDATE events SET data = json_remove(data, '$.wake.bearer', '$.wake.secret', '$.wake.token')
WHERE type IN ('resident.added', 'resident.updated') AND json_type(data, '$.wake') = 'object';

-- A wake type without credentials needs no row.
DELETE FROM wake_secrets WHERE bearer = '' AND secret = '' AND token = '';
