CREATE TABLE invites(email TEXT PRIMARY KEY, google_subject TEXT NOT NULL UNIQUE);
INSERT INTO invites(email, google_subject) VALUES ('owner', lower(hex(randomblob(32))));
CREATE TABLE owner_sessions(token_hash TEXT PRIMARY KEY, expires_at INTEGER NOT NULL);
