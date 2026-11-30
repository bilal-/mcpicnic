CREATE TABLE hub_clients (
  id TEXT PRIMARY KEY,
  assistant_id TEXT NOT NULL,
  redirect_uri TEXT NOT NULL,
  auth_method TEXT NOT NULL,
  secret_hash TEXT,
  created_at INTEGER NOT NULL
);
CREATE TABLE hub_requests (
  id TEXT PRIMARY KEY,
  browser_hash TEXT NOT NULL,
  viewer_subject TEXT REFERENCES invites(google_subject) ON DELETE CASCADE,
  client_id TEXT NOT NULL REFERENCES hub_clients(id) ON DELETE CASCADE,
  resource TEXT NOT NULL,
  challenge TEXT NOT NULL,
  state TEXT,
  expires_at INTEGER NOT NULL
);
CREATE INDEX hub_requests_client ON hub_requests(client_id);
CREATE INDEX hub_requests_expiry ON hub_requests(expires_at);
CREATE TABLE hub_grants (
  id TEXT PRIMARY KEY,
  subject TEXT NOT NULL REFERENCES invites(google_subject) ON DELETE CASCADE,
  client_id TEXT NOT NULL REFERENCES hub_clients(id) ON DELETE CASCADE,
  resource TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  challenge TEXT,
  code_hash TEXT UNIQUE,
  access_hash TEXT UNIQUE,
  access_expiry INTEGER,
  refresh_hash TEXT UNIQUE
);
CREATE INDEX hub_grants_client ON hub_grants(client_id);
CREATE INDEX hub_grants_subject ON hub_grants(subject);
CREATE INDEX hub_grants_expiry ON hub_grants(expires_at);
CREATE TABLE hub_connections (
  grant_id TEXT NOT NULL REFERENCES hub_grants(id) ON DELETE CASCADE,
  app_id TEXT NOT NULL,
  connection_id TEXT NOT NULL,
  label TEXT NOT NULL,
  permissions TEXT NOT NULL,
  PRIMARY KEY (grant_id, app_id, connection_id)
);
CREATE TABLE hub_spent_refresh (
  token_hash TEXT PRIMARY KEY,
  grant_id TEXT NOT NULL REFERENCES hub_grants(id) ON DELETE CASCADE,
  expires_at INTEGER NOT NULL
);
CREATE INDEX hub_spent_refresh_expiry ON hub_spent_refresh(expires_at);
