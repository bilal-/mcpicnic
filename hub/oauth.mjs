import { assistants, apps, supportedOperations, publicAssistant } from './catalog.mjs';
import { connections } from './adapters.mjs';
import { upstreamConnections, upstreamPins } from './upstream.mjs';
import {
  challenge,
  empty,
  hash,
  json,
  jsonBody,
  now,
  query,
  randomToken,
  readBody,
  validToken
} from './common.mjs';

const consentCookie = '__Host-picnic-consent';
const day = 86400;
const sessionDuration = 30 * day;
const secretMethods = ['none', 'client_secret_basic', 'client_secret_post'];
const err = (code, status = 400) => json({ error: code }, status);
const sameOrigin = (req) =>
  req.headers.get('Origin') === new URL(req.url).origin && req.headers.get('Sec-Fetch-Site') !== 'cross-site';
function browserToken(req) {
  const value = req.headers
    .get('Cookie')
    ?.split(';')
    .map((c) => c.trim())
    .find((c) => c.startsWith(consentCookie + '='))
    ?.slice(consentCookie.length + 1);
  return validToken(value) ? value : null;
}
export const consentRequestId = (value) => (validToken(value) ? value : null);
export function discovery(path, origin) {
  const resource = origin + '/mcp';
  if (path === '/.well-known/oauth-protected-resource/mcp' || path === '/.well-known/oauth-protected-resource') {
    return json({
      resource,
      resource_name: 'MCPicnic',
      authorization_servers: [origin],
      scopes_supported: ['mcp'],
      bearer_methods_supported: ['header']
    });
  }
  return json({
    issuer: origin,
    authorization_endpoint: origin + '/oauth/authorize',
    token_endpoint: origin + '/oauth/token',
    registration_endpoint: origin + '/oauth/register',
    revocation_endpoint: origin + '/oauth/revoke',
    scopes_supported: ['mcp'],
    response_types_supported: ['code'],
    grant_types_supported: ['authorization_code', 'refresh_token'],
    code_challenge_methods_supported: ['S256'],
    token_endpoint_auth_methods_supported: secretMethods,
    revocation_endpoint_auth_methods_supported: secretMethods,
    authorization_response_iss_parameter_supported: true
  });
}
function recognized(uris) {
  if (!Array.isArray(uris) || uris.length !== 1 || typeof uris[0] !== 'string') return null;
  return Object.values(assistants).find((assistant) => assistant.redirectUris.includes(uris[0]));
}
async function cleanup(db) {
  const time = now();
  return db.batch([
    query(db, 'DELETE FROM hub_requests WHERE expires_at <= ?', time),
    query(db, 'DELETE FROM hub_grants WHERE expires_at <= ?', time),
    query(db, 'DELETE FROM hub_spent_refresh WHERE expires_at <= ?', time),
    query(
      db,
      'DELETE FROM hub_clients WHERE created_at < ? AND NOT EXISTS (SELECT 1 FROM hub_grants WHERE client_id = hub_clients.id) AND NOT EXISTS (SELECT 1 FROM hub_requests WHERE client_id = hub_clients.id)',
      time - 90 * day
    ),
    // Under registration pressure reclaim idle, unused registrations. Active grants and consent requests stay valid.
    query(
      db,
      'DELETE FROM hub_clients WHERE id IN (SELECT id FROM hub_clients WHERE (SELECT COUNT(*) FROM hub_clients)>=4096 AND created_at<? AND NOT EXISTS (SELECT 1 FROM hub_grants WHERE client_id = hub_clients.id) AND NOT EXISTS (SELECT 1 FROM hub_requests WHERE client_id = hub_clients.id) ORDER BY created_at LIMIT 32)',
      time - 600
    )
  ]);
}
async function register(req, db) {
  let data;
  try {
    data = await jsonBody(req, 8192);
  } catch {
    return err('invalid_client_metadata');
  }
  const assistant = recognized(data?.redirect_uris);
  if (!assistant) return err('invalid_redirect_uri');
  const method = data.token_endpoint_auth_method ?? 'client_secret_basic';
  if (
    !secretMethods.includes(method) ||
    (data.grant_types &&
      (!Array.isArray(data.grant_types) ||
        !data.grant_types.includes('authorization_code') ||
        data.grant_types.some((v) => !['authorization_code', 'refresh_token'].includes(v)))) ||
    (data.response_types &&
      (!Array.isArray(data.response_types) ||
        data.response_types.length !== 1 ||
        data.response_types[0] !== 'code')) ||
    (data.scope && data.scope !== 'mcp')
  )
    return err('invalid_client_metadata');
  const secret = method === 'none' ? null : randomToken();
  const id = randomToken(),
    time = now();
  await cleanup(db);
  const change = await query(
    db,
    'INSERT INTO hub_clients (id,assistant_id,redirect_uri,auth_method,secret_hash,created_at) SELECT ?,?,?,?,?,? WHERE (SELECT COUNT(*) FROM hub_clients)<4096',
    id,
    assistant.id,
    data.redirect_uris[0],
    method,
    secret && (await hash(secret)),
    time
  ).run();
  if (!change.meta.changes) return err('temporarily_unavailable', 503);
  return json(
    {
      client_id: id,
      client_name: assistant.name,
      client_id_issued_at: time,
      redirect_uris: data.redirect_uris,
      token_endpoint_auth_method: method,
      ...(secret && { client_secret: secret, client_secret_expires_at: 0 }),
      grant_types: ['authorization_code', 'refresh_token'],
      response_types: ['code'],
      scope: 'mcp'
    },
    201
  );
}
function callback(client, origin, state, values) {
  const out = new URL(client.redirect_uri);
  for (const [key, value] of Object.entries(values)) out.searchParams.set(key, value);
  if (state !== null) out.searchParams.set('state', state);
  out.searchParams.set('iss', origin);
  return out.href;
}
function duplicates(params) {
  return new Set(params.keys()).size !== [...params.keys()].length;
}
async function authorize(req, db, url) {
  const p = url.searchParams;
  if (duplicates(p) || url.search.length > 8192 || !validToken(p.get('client_id'))) return err('invalid_request');
  const client = await query(
    db,
    'SELECT id,assistant_id,redirect_uri FROM hub_clients WHERE id=?',
    p.get('client_id')
  ).first();
  if (!client || p.get('redirect_uri') !== client.redirect_uri) return err('invalid_request');
  const state = p.get('state');
  const redirectError = (code) => empty(302, { Location: callback(client, url.origin, state, { error: code }) });
  if (state && state.length > 1024) return err('invalid_request');
  if (p.get('response_type') !== 'code') return redirectError('unsupported_response_type');
  if (p.has('resource') && p.get('resource') !== url.origin + '/mcp') return redirectError('invalid_target');
  if (p.get('scope') && p.get('scope') !== 'mcp') return redirectError('invalid_scope');
  if (p.get('code_challenge_method') !== 'S256' || !/^[A-Za-z0-9_-]{43}$/.test(p.get('code_challenge') || ''))
    return redirectError('invalid_request');
  const id = randomToken(),
    nonce = browserToken(req) || randomToken(),
    time = now();
  await query(db, 'DELETE FROM hub_requests WHERE expires_at<=?', time).run();
  const result = await query(
    db,
    'INSERT INTO hub_requests (id,browser_hash,client_id,resource,challenge,state,expires_at) SELECT ?,?,?,?,?,?,? WHERE (SELECT COUNT(*) FROM hub_requests)<4096',
    id,
    await hash(nonce),
    client.id,
    url.origin + '/mcp',
    p.get('code_challenge'),
    state,
    time + 600
  ).run();
  if (!result.meta.changes) return redirectError('temporarily_unavailable');
  return empty(302, {
    Location: '/consent?request=' + id,
    'Set-Cookie': consentCookie + '=' + nonce + '; Path=/; HttpOnly; Secure; SameSite=Lax; Max-Age=900'
  });
}
async function pending(req, db, id) {
  const nonce = browserToken(req);
  if (!validToken(id) || !nonce) return null;
  return query(
    db,
    'SELECT r.*,c.assistant_id,c.redirect_uri FROM hub_requests r JOIN hub_clients c ON c.id=r.client_id WHERE r.id=? AND r.browser_hash=? AND r.expires_at>? AND r.resource=?',
    id,
    await hash(nonce),
    now(),
    new URL(req.url).origin + '/mcp'
  ).first();
}
function permissionOptions(app, assistant) {
  // Every reviewed upstream tool is a read in the pilot.
  if (app.upstream) {
    // Only the tools this assistant's manifest lists can be granted to it.
    const capabilities = app.capabilities.filter((cap) => assistant.operations.includes(cap.id.replace('.', '__')));
    return { capabilities, read_only_permissions: capabilities.map((cap) => cap.id) };
  }
  const operations = supportedOperations(app, assistant).map(([, operation]) => operation);
  const requirements = operations.map(operation => operation.required);
  const offered = app.capabilities.flatMap(capability => {
    const uses = requirements.filter(required => required.includes(capability.id));
    if (!uses.length) return [];
    const requires = uses[0].filter(id => id !== capability.id && uses.every(required => required.includes(id)));
    return [{ ...capability, ...(requires.length && { requires }) }];
  });
  const readOnly = new Set(operations.filter(op => op.tool.annotations?.readOnlyHint === true).flatMap(op => op.required));
  // A shared permission can enable multiple tools. Offer a preset only when the combination is read-only.
  const enablesWrites = operations.some(op => op.tool.annotations?.readOnlyHint !== true && op.required.every(id => readOnly.has(id)));
  return {
    capabilities: offered,
    read_only_permissions: enablesWrites ? [] : offered.filter(cap => readOnly.has(cap.id)).map(cap => cap.id)
  };
}
async function consentAccounts(env, subject, assistant, fetcher) {
  const permitted = new Map();
  for (const app of Object.values(apps)) {
    const options = permissionOptions(app, assistant);
    if (options.capabilities.length) permitted.set(app.id, options);
  }
  const accounts = [
    ...(await connections(env, subject, fetcher, [...permitted.keys()].filter((id) => !apps[id].upstream))),
    ...(await upstreamConnections(env, subject)).filter((account) => permitted.has(account.app_id))
  ];
  return accounts.map((account) => ({ ...account, ...permitted.get(account.app_id) }));
}
function selected(picks, accounts) {
  if (!Array.isArray(picks) || !picks.length || picks.length > 48) return null;
  const result = [],
    seen = new Set();
  for (const pick of picks) {
    const account = accounts.find(
      (item) => item.app_id === pick?.app_id && item.connection_id === pick?.connection_id
    );
    const key = account && account.app_id + '/' + account.connection_id;
    if (
      !account ||
      account.status === 'needs_pairing' ||
      seen.has(key) ||
      !Array.isArray(pick.permissions) ||
      !pick.permissions.length ||
      pick.permissions.length > account.capabilities.length
    )
      return null;
    const allowed = new Set(account.capabilities.map((capability) => capability.id));
    if (
      pick.permissions.some((id) => !allowed.has(id)) ||
      new Set(pick.permissions).size !== pick.permissions.length
    )
      return null;
    result.push({ ...account, permissions: pick.permissions });
    seen.add(key);
  }
  return result;
}
async function consent(req, env, account, fetcher) {
  if (!account) return json({}, 401);
  const db = env.AUTH;
  if (req.method === 'GET') {
    const row = await pending(req, db, new URL(req.url).searchParams.get('request'));
    if (!row) return json({}, 404);
    const claimed = await query(
      db,
      'UPDATE hub_requests SET viewer_subject=? WHERE id=? AND (viewer_subject IS NULL OR viewer_subject=?) AND expires_at>?',
      account.google_subject,
      row.id,
      account.google_subject,
      now()
    ).run();
    if (!claimed.meta.changes) return json({}, 404);
    const accounts = await consentAccounts(env, account.google_subject, assistants[row.assistant_id], fetcher);
    // An older UI renders this list on every row. Only offer capabilities applicable to every account.
    const capabilities = (accounts[0]?.capabilities ?? []).filter((capability) =>
      accounts.every((account) => account.capabilities.some((entry) => entry.id === capability.id))
    );
    return json({ assistant: publicAssistant(row.assistant_id), accounts, capabilities });
  }
  if (req.method !== 'POST') return empty(405, { Allow: 'GET, POST' });
  if (!sameOrigin(req)) return json({}, 403);
  let input;
  try {
    input = await jsonBody(req, 16384);
  } catch {
    return json({}, 400);
  }
  const row = await pending(req, db, input?.request);
  if (!row || row.viewer_subject !== account.google_subject) return json({}, 404);
  const origin = new URL(req.url).origin;
  if (input.decision === 'deny') {
    const removed = await query(db, 'DELETE FROM hub_requests WHERE id=? AND expires_at>?', row.id, now()).run();
    return removed.meta.changes
      ? json({ redirect: callback(row, origin, row.state, { error: 'access_denied' }) })
      : json({}, 404);
  }
  if (input.decision !== 'allow') return json({}, 400);
  const accounts = await consentAccounts(env, account.google_subject, assistants[row.assistant_id], fetcher);
  const choices = selected(input.connections, accounts);
  if (!choices) return json({}, 400);
  // The grant approves the upstream schemas seen now; a later change hides the tool until approved again.
  try {
    for (const choice of choices)
      if (apps[choice.app_id].upstream)
        choice.pins = await upstreamPins(env, account.google_subject, choice.app_id, choice.connection_id, choice.permissions, fetcher);
  } catch {
    return json({ error: 'upstream_unavailable' }, 502);
  }
  const grant = randomToken(),
    code = randomToken(),
    time = now();
  // D1 batches are atomic. Only the first decision on an unexpired request can create a grant.
  const result = await db.batch([
    query(
      db,
      'INSERT INTO hub_grants (id,subject,client_id,resource,created_at,expires_at,challenge,code_hash) SELECT ?,?,client_id,resource,?,?,challenge,? FROM hub_requests WHERE id=? AND expires_at>?',
      grant,
      account.google_subject,
      time,
      time + 180,
      await hash(code),
      row.id,
      time
    ),
    ...choices.map((choice) =>
      query(
        db,
        'INSERT INTO hub_connections (grant_id,app_id,connection_id,label,permissions,pins) SELECT id,?,?,?,?,? FROM hub_grants WHERE id=?',
        choice.app_id,
        choice.connection_id,
        choice.label,
        JSON.stringify(choice.permissions),
        choice.pins ? JSON.stringify(choice.pins) : null,
        grant
      )
    ),
    query(db, 'DELETE FROM hub_requests WHERE id=?', row.id)
  ]);
  return result[0].meta.changes ? json({ redirect: callback(row, origin, row.state, { code }) }) : json({}, 404);
}
async function credentials(req, db, form) {
  let id = form.get('client_id'),
    secret = form.get('client_secret'),
    method = secret === null ? 'none' : 'client_secret_post';
  if (req.headers.has('authorization')) {
    if (secret !== null) return null;
    const raw = req.headers.get('authorization').match(/^Basic ([a-zA-Z0-9+/=]+)$/i);
    if (!raw) return null;
    try {
      const decoded = atob(raw[1]),
        pos = decoded.indexOf(':');
      if (pos < 0) return null;
      const login = decodeURIComponent(decoded.slice(0, pos));
      if (id && id !== login) return null;
      id = login;
      secret = decodeURIComponent(decoded.slice(pos + 1));
      method = 'client_secret_basic';
    } catch {
      return null;
    }
  }
  if (!validToken(id)) return null;
  const digest = secret && validToken(secret) ? await hash(secret) : null;
  return query(
    db,
    'SELECT id,redirect_uri FROM hub_clients WHERE id=? AND auth_method=? AND secret_hash IS ?',
    id,
    method,
    digest
  ).first();
}
async function exchange(req, db, url, revoke) {
  let form;
  try {
    form = new URLSearchParams(await readBody(req, 8192, 'application/x-www-form-urlencoded'));
  } catch {
    return err('invalid_request');
  }
  if (duplicates(form)) return err('invalid_request');
  const client = await credentials(req, db, form);
  if (!client) return json({ error: 'invalid_client' }, 401, { 'WWW-Authenticate': 'Basic realm="MCPicnic"' });
  if (revoke) {
    if (validToken(form.get('token'))) {
      const digest = await hash(form.get('token'));
      await query(
        db,
        'DELETE FROM hub_grants WHERE client_id=? AND (access_hash=? OR refresh_hash=?)',
        client.id,
        digest,
        digest
      ).run();
    }
    return empty(200);
  }
  const resource = url.origin + '/mcp';
  if (form.has('resource') && form.get('resource') !== resource) return err('invalid_target');
  if (form.get('scope') && form.get('scope') !== 'mcp') return err('invalid_scope');
  const access = randomToken(),
    refresh = randomToken(),
    time = now(),
    accessHash = await hash(access),
    refreshHash = await hash(refresh);
  const bind = [accessHash, time + 3600, refreshHash, time + sessionDuration];
  let changed;
  if (form.get('grant_type') === 'authorization_code') {
    const verifier = form.get('code_verifier'),
      code = form.get('code');
    if (
      !validToken(code) ||
      !/^[A-Za-z0-9._~-]{43,128}$/.test(verifier || '') ||
      form.get('redirect_uri') !== client.redirect_uri
    )
      return err('invalid_grant');
    changed = await query(
      db,
      'UPDATE hub_grants SET access_hash=?,access_expiry=?,refresh_hash=?,expires_at=?,code_hash=NULL,challenge=NULL WHERE client_id=? AND resource=? AND code_hash=? AND challenge=? AND expires_at>?',
      ...bind,
      client.id,
      resource,
      await hash(code),
      await challenge(verifier),
      time
    ).run();
  } else if (form.get('grant_type') === 'refresh_token') {
    if (!validToken(form.get('refresh_token'))) return err('invalid_grant');
    const digest = await hash(form.get('refresh_token'));
    const where = 'client_id=? AND resource=? AND refresh_hash=? AND expires_at>?';
    const params = [client.id, resource, digest, time];
    // Check the presented token before rotation. If two live requests observed it as current, only
    // one CAS wins; the loser gets invalid_grant without cancelling the winner's new credentials.
    const current = await query(db, 'SELECT id FROM hub_grants WHERE ' + where, ...params).first();
    if (!current) {
      // A previously used refresh token indicates a compromised token family.
      await query(
        db,
        'DELETE FROM hub_grants WHERE client_id=? AND resource=? AND id IN (SELECT grant_id FROM hub_spent_refresh WHERE token_hash=? AND expires_at>?)',
        client.id,
        resource,
        digest,
        time
      ).run();
      return err('invalid_grant');
    }
    const rotated = await db.batch([
      query(db, 'DELETE FROM hub_spent_refresh WHERE expires_at<=?', time),
      query(
        db,
        'INSERT INTO hub_spent_refresh(token_hash,grant_id,expires_at) SELECT refresh_hash,id,expires_at FROM hub_grants WHERE ' +
          where,
        ...params
      ),
      query(
        db,
        'UPDATE hub_grants SET access_hash=?,access_expiry=?,refresh_hash=?,expires_at=? WHERE ' + where,
        ...bind,
        ...params
      )
    ]);
    changed = rotated[2];
  } else return err('unsupported_grant_type');
  if (!changed.meta.changes) return err('invalid_grant');
  return json({
    access_token: access,
    token_type: 'Bearer',
    expires_in: 3600,
    refresh_token: refresh,
    scope: 'mcp'
  });
}
async function accountPermissions(req, env, subject, grantId, fetcher) {
  const db = env.AUTH;
  if (!['GET', 'PATCH'].includes(req.method)) return empty(405, { Allow: 'GET, PATCH' });
  if (req.method === 'PATCH' && !sameOrigin(req)) return json({}, 403);
  const params = new URL(req.url).searchParams;
  const appId = params.get('app_id'), connectionId = params.get('connection_id');
  if (!appId || !connectionId) return json({}, 400);
  const activeGrant = 'SELECT id FROM hub_grants WHERE id=? AND subject=? AND access_hash IS NOT NULL AND expires_at>?';
  const row = await query(db,
    'SELECT a.permissions,a.pins,c.assistant_id FROM hub_connections a JOIN hub_grants g ON g.id=a.grant_id JOIN hub_clients c ON c.id=g.client_id WHERE a.app_id=? AND a.connection_id=? AND a.grant_id IN (' + activeGrant + ')',
    appId, connectionId, grantId, subject, now()).first();
  if (!row || !Object.hasOwn(apps, appId) || !assistants[row.assistant_id]) return json({}, 404);
  const options = permissionOptions(apps[appId], assistants[row.assistant_id]);
  const permissions = JSON.parse(row.permissions);
  if (req.method === 'GET') return json({ ...options, permissions });
  let input;
  try {
    input = await jsonBody(req, 16384);
  } catch {
    return json({}, 400);
  }
  const next = input?.permissions;
  if (!Array.isArray(next) || !Array.isArray(input.previous_permissions)) return json({}, 400);
  const chosen = new Set(next);
  const accepted = options.capabilities.filter(cap => chosen.has(cap.id));
  if (accepted.length !== next.length || accepted.some(cap => cap.requires?.some(id => !chosen.has(id)))) return json({}, 400);
  if (JSON.stringify(input.previous_permissions) !== JSON.stringify(permissions)) return err('permissions_changed', 409);
  const chosenIds = accepted.map(cap => cap.id);
  // An upstream account approves the tool schemas seen now when a tool is added
  // or the member asks to approve again. Removing tools needs no upstream, so
  // narrowing a grant works while the other app is unavailable.
  let pins = null;
  if (apps[appId].upstream) {
    const adds = chosenIds.some(id => !permissions.includes(id));
    if (adds || input.reapprove === true) {
      try {
        pins = await upstreamPins(env, subject, appId, connectionId, chosenIds, fetcher);
      } catch {
        return err('upstream_unavailable', 502);
      }
      if (!pins) return json({}, 404);
    } else {
      const kept = JSON.parse(row.pins ?? '{}');
      pins = Object.fromEntries(Object.entries(kept).filter(([name]) => chosenIds.includes(appId + '.' + name)));
    }
  }
  // The owner, live grant and previous selection must still match at the moment the write commits.
  const result = await query(db,
    'UPDATE hub_connections SET permissions=?,pins=? WHERE app_id=? AND connection_id=? AND permissions=? AND pins IS ? AND grant_id IN (' + activeGrant + ')',
    JSON.stringify(chosenIds), pins && JSON.stringify(pins), appId, connectionId, row.permissions, row.pins, grantId, subject, now()).run();
  return result.meta.changes ? empty(204) : err('permissions_changed', 409);
}

async function grants(req, env, account, path, fetcher) {
  const db = env.AUTH;
  if (!account) return json({}, 401);
  const subject = account.google_subject;
  const editor = path.match(/^\/api\/grants\/([a-f0-9]{64})\/permissions$/);
  if (editor) return accountPermissions(req, env, subject, editor[1], fetcher);
  if (req.method === 'GET' && path === '/api/grants') {
    const { results } = await query(
      db,
      'SELECT g.id,c.assistant_id,g.created_at,a.app_id,a.connection_id,a.label,a.permissions FROM hub_grants g JOIN hub_clients c ON c.id=g.client_id LEFT JOIN hub_connections a ON a.grant_id=g.id WHERE g.subject=? AND g.access_hash IS NOT NULL AND g.expires_at>? ORDER BY g.created_at DESC,g.id,a.label',
      subject,
      now()
    ).all();
    const items = new Map();
    for (const row of results) {
      if (!items.has(row.id))
        items.set(row.id, {
          id: row.id,
          assistant: publicAssistant(row.assistant_id),
          created_at: new Date(row.created_at * 1000).toISOString(),
          connections: []
        });
      if (row.connection_id) {
        const permissions = JSON.parse(row.permissions);
        const capabilities = (apps[row.app_id]?.capabilities ?? []).filter((cap) => permissions.includes(cap.id));
        items.get(row.id).connections.push({
          app_id: row.app_id,
          connection_id: row.connection_id,
          label: row.label,
          permissions,
          capabilities
        });
      }
    }
    return json({ grants: [...items.values()] });
  }
  if (req.method === 'DELETE' && path.startsWith('/api/grants/') && validToken(path.slice(12))) {
    if (!sameOrigin(req)) return json({}, 403);
    const changed = await query(
      db,
      'DELETE FROM hub_grants WHERE id=? AND subject=?',
      path.slice(12),
      subject
    ).run();
    return changed.meta.changes ? empty(204) : json({}, 404);
  }
  return json({}, 405);
}
export async function forgetConnection(db, subject, app, id) {
  await query(
    db,
    'DELETE FROM hub_connections WHERE grant_id IN (SELECT id FROM hub_grants WHERE subject=?) AND app_id=? AND connection_id=?',
    subject,
    app,
    id
  ).run();
}
export async function oauth(req, env, account, fetcher) {
  const url = new URL(req.url),
    path = url.pathname;
  if (path.startsWith('/.well-known/'))
    return req.method === 'GET' ? discovery(path, url.origin) : empty(405, { Allow: 'GET' });
  if (path === '/api/consent') return consent(req, env, account, fetcher);
  if (path.startsWith('/api/grants')) return grants(req, env, account, path, fetcher);
  if (path === '/oauth/authorize')
    return req.method === 'GET' ? authorize(req, env.AUTH, url) : empty(405, { Allow: 'GET' });
  if (req.method !== 'POST') return empty(405, { Allow: 'POST' });
  if (path === '/oauth/register') return register(req, env.AUTH);
  if (path === '/oauth/token' || path === '/oauth/revoke')
    return exchange(req, env.AUTH, url, path === '/oauth/revoke');
  return json({}, 404);
}
