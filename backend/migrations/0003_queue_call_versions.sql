ALTER TABLE entries ADD COLUMN call_version bigint NOT NULL DEFAULT 0;
-- Preserve the ability to finish a visit already in progress at upgrade time.
UPDATE entries SET call_version=1 WHERE state='called';

ALTER TABLE notifications ADD COLUMN call_version bigint;
ALTER TABLE notifications ADD COLUMN discarded_at timestamptz;
-- Legacy call identities contain a UUID, not a recoverable visit version.
-- Legacy near notices also cannot prove they predate no intervening call.
UPDATE notifications SET discarded_at=now()
WHERE delivered_at IS NULL AND (kind='near' OR kind='call' OR kind LIKE 'call-%');
