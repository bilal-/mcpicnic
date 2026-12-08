CREATE TABLE hub_upstream_clients (
  app_id TEXT NOT NULL,
  issuer TEXT NOT NULL,
  redirect_uri TEXT NOT NULL,
  client_id TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  PRIMARY KEY (app_id, issuer, redirect_uri)
);
CREATE TABLE hub_upstream_links (
  state_hash TEXT PRIMARY KEY,
  subject TEXT NOT NULL REFERENCES invites(google_subject) ON DELETE CASCADE,
  session_hash TEXT,
  browser_hash TEXT NOT NULL,
  app_id TEXT NOT NULL,
  label TEXT NOT NULL,
  sealed TEXT NOT NULL,
  code TEXT,
  handle_hash TEXT UNIQUE,
  expires_at INTEGER NOT NULL
);
CREATE INDEX hub_upstream_links_browser ON hub_upstream_links(browser_hash);
CREATE INDEX hub_upstream_links_expiry ON hub_upstream_links(expires_at);
CREATE TABLE hub_upstream_connections (
  app_id TEXT NOT NULL,
  connection_id TEXT NOT NULL,
  subject TEXT NOT NULL REFERENCES invites(google_subject) ON DELETE CASCADE,
  label TEXT NOT NULL,
  status TEXT NOT NULL,
  tokens TEXT NOT NULL,
  version INTEGER NOT NULL DEFAULT 0,
  refresh_until INTEGER,
  snapshot TEXT,
  snapshot_at INTEGER,
  created_at INTEGER NOT NULL,
  PRIMARY KEY (app_id, connection_id)
);
CREATE INDEX hub_upstream_connections_subject ON hub_upstream_connections(subject);
ALTER TABLE hub_connections ADD COLUMN pins TEXT;
