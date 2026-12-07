import assert from 'node:assert/strict';
import { readFile, readdir } from 'node:fs/promises';
import test from 'node:test';
import { Miniflare, convertV4MiniflareOptions } from 'miniflare';
import { handleHub, forgetConnection } from '../../hub/index.mjs';
import { assistants, apps, discoveryTool, validateCoverage } from '../../hub/catalog.mjs';
import { providers, matches } from '../../hub/adapters.mjs';
import { challenge, hash, randomToken } from '../../hub/common.mjs';

const origin = 'https://hub.example.org';
const resource = origin + '/mcp';
const callback = 'https://claude.ai/api/mcp/auth_callback';
const alice = { google_subject: 'subject-alice' },
  bob = { google_subject: 'subject-bob' };
const accounts = { a1: 'Work', a2: 'Personal', b1: 'Personal' };
const jsonHeaders = { 'Content-Type': 'application/json', Origin: origin };
async function setup(t, respond) {
  const mf = new Miniflare(
    convertV4MiniflareOptions({ modules: true, script: 'export default {}', d1Databases: ['AUTH'] })
  );
  t.after(() => mf.dispose());
  const db = await mf.getD1Database('AUTH');
  await db.prepare('CREATE TABLE invites (google_subject TEXT UNIQUE)').run();
  const migrations = new URL('../../hub/migrations/', import.meta.url);
  for (const name of (await readdir(migrations)).filter((n) => n.endsWith('.sql')).sort()) {
    const migration = await readFile(new URL(name, migrations), 'utf8');
    for (const statement of migration.split(';').filter((s) => s.trim())) await db.prepare(statement).run();
  }
  for (const member of [alice, bob])
    await db.prepare('INSERT INTO invites VALUES (?)').bind(member.google_subject).run();
  const env = {
    HUB_ORIGIN: origin,
    AUTH: db,
    WHATSAPP_ADAPTER_ORIGIN: 'https://adapter.example.org',
    WHATSAPP_ADAPTER_TOKEN: 'synthetic-service-key'
  };
  const aliceOwner = await hash('mcpicnic:whatsapp:' + alice.google_subject),
    bobOwner = await hash('mcpicnic:whatsapp:' + bob.google_subject);
  const calls = [];
  const adapter = async (url, init) => {
    const headers = new Headers(init.headers),
      owner = headers.get('X-MCPicnic-Owner');
    assert.equal(headers.get('Authorization'), 'Bearer synthetic-service-key');
    assert([aliceOwner, bobOwner].includes(owner));
    const ids = owner === aliceOwner ? ['a1', 'a2'] : ['b1'];
    if (url.pathname === '/v1/connections') {
      return Response.json({
        connections: ids.map((id) => ({ connection_id: id, label: accounts[id], status: 'ready' }))
      });
    }
    const [, connection, name] = url.pathname.match(/^\/v1\/connections\/([^/]+)\/operations\/(.+)$/) || [];
    assert(ids.includes(connection));
    assert.equal(init.method, 'POST');
    const grant = headers.get('X-MCPicnic-Grant'),
      args = JSON.parse(init.body);
    assert.match(grant, /^[a-f0-9]{64}$/);
    assert(!Object.hasOwn(args, 'connection_id'));
    calls.push({
      grant,
      name,
      connection,
      args,
      directoryCapability: headers.get('X-MCPicnic-Directory-Capability'),
      targetCapabilities: headers.get('X-MCPicnic-Target-Capabilities'),
      historyWait: headers.get('X-MCPicnic-History-Wait'),
      messageRead: headers.get('X-MCPicnic-Message-Read'), richRead: headers.get('X-MCPicnic-Rich-Read'), contactRef: headers.get('X-MCPicnic-Contact-Reference'), historyRef: headers.get('X-MCPicnic-History-Read')
    });
    const custom = await respond?.(name, args, connection);
    if (custom) return custom;
    if (['whatsapp_list_status_activity', 'whatsapp_list_observed_pins'].includes(name)) {
      return Response.json({
        coverage: 'partial',
        watch_started_at: '2026-12-01T10:00:00Z',
        watch_expires_at: '2026-12-01T10:05:00Z',
        items: [
          { id: 'opaque-observation', observed_at: '2026-12-01T10:00:15Z', expires_at: '2026-12-01T10:04:00Z' }
        ]
      });
    }
    if (name === 'whatsapp_get_chat_settings')
      return Response.json({ coverage: 'unknown', pinned: null, archived: null });
    if (name === 'whatsapp_search_history') return Response.json({messages: [], history_coverage: 'partial', sync_state: 'pending'});
    if (name === 'whatsapp_list_statuses') return Response.json({items: [], coverage: 'partial', snapshot_state: 'not_requested'});
    if (name === 'whatsapp_download_media') return Response.json({data_base64:'AQID',mime_type:'image/png',size:3,filename:'fixture.png'});
    if (name === 'whatsapp_send_media') return Response.json({status:'accepted',message_id:'opaque'});
    if (name.startsWith('whatsapp_list_')) {
      const prefix = {
        whatsapp_list_groups: 'wdg',
        whatsapp_list_communities: 'wdm',
        whatsapp_list_contacts: 'wdc'
      }[name];
      return Response.json({ items: [{ id: prefix + '.synthetic', label: 'Synthetic item' }] });
    }
    if (name === 'get_message_receipt')
      return Response.json({ state: 'unknown', audience: 'unknown', coverage: 'partial' });
    if (name === 'send_message') return Response.json({ status: 'accepted', message_id: 'sent' });
    if (name === 'list_threads')
      return Response.json({
        threads: [{ conversation_id: 'opaque-self', label: 'Message yourself' }],
        history_coverage: 'partial'
      });
    return Response.json({ messages: [], history_coverage: 'partial' });
  };
  const call = (path, init, account) => handleHub(new Request(new URL(path, origin), init), env, account, adapter);
  const post = (path, body, headers = {}, account) =>
    call(path, { method: 'POST', headers: { ...jsonHeaders, ...headers }, body: JSON.stringify(body) }, account);
  const register = async (method = 'none', redirectUri = callback) => {
    const r = await post('/oauth/register', {
      client_name: 'Untrusted name',
      redirect_uris: [redirectUri],
      token_endpoint_auth_method: method
    });
    assert.equal(r.status, 201);
    return r.json();
  };
  const begin = async (client) => {
    const verifier = randomToken(),
      state = randomToken();
    const params = new URLSearchParams({
      response_type: 'code',
      resource,
      scope: 'mcp',
      client_id: client.client_id,
      redirect_uri: client.redirect_uris[0],
      code_challenge_method: 'S256',
      code_challenge: await challenge(verifier),
      state
    });
    const r = await call('/oauth/authorize?' + params);
    assert.equal(r.status, 302);
    const request = new URL(r.headers.get('location'), origin).searchParams.get('request'),
      cookie = r.headers.get('set-cookie').split(';')[0];
    return { verifier, state, request, cookie };
  };
  const consent = (flow, account, connections, decision = 'allow') =>
    post('/api/consent', { request: flow.request, decision, connections }, { cookie: flow.cookie }, account);
  const exchange = (client, fields, path = '/oauth/token') => {
    const headers = { 'content-type': 'application/x-www-form-urlencoded' };
    const body = new URLSearchParams({ client_id: client.client_id, ...fields });
    if (client.token_endpoint_auth_method === 'client_secret_post')
      body.set('client_secret', client.client_secret);
    if (client.token_endpoint_auth_method === 'client_secret_basic')
      headers.authorization = 'Basic ' + btoa(client.client_id + ':' + client.client_secret);
    return call(path, { method: 'POST', headers, body });
  };
  const ask = async (client, flow, user, picks) => {
    const r = await consent(flow, user, picks);
    assert.equal(r.status, 200);
    const redirect = new URL((await r.json()).redirect);
    assert.equal(redirect.origin + redirect.pathname, client.redirect_uris[0]);
    assert.equal(redirect.searchParams.get('state'), flow.state);
    return {
      grant_type: 'authorization_code',
      code: redirect.searchParams.get('code'),
      redirect_uri: client.redirect_uris[0],
      resource,
      code_verifier: flow.verifier
    };
  };
  const rpc = (token, method, params = {}, headers = {}) =>
    post('/mcp', { jsonrpc: '2.0', id: 1, method, params }, { authorization: 'Bearer ' + token, ...headers });
  const pick = (connection_id, ...permissions) => ({ app_id: 'whatsapp', connection_id, permissions });
  const grant = async (client, user, picks) => {
    const flow = await begin(client);
    assert.equal(
      (await call('/api/consent?request=' + flow.request, { headers: { cookie: flow.cookie } }, user)).status,
      200
    );
    const fields = await ask(client, flow, user, picks),
      issued = await exchange(client, fields);
    assert.equal(issued.status, 200);
    return issued.json();
  };
  return { env, db, call, post, register, begin, consent, ask, exchange, rpc, pick, grant, calls };
}
test('OAuth challenge, resource and browser binding; dynamic registration ignores client branding', async (t) => {
  const s = await setup(t);
  const auth = await s.call('/mcp');
  assert.equal(auth.status, 401);
  assert.match(auth.headers.get('WWW-Authenticate'), /oauth-protected-resource\/mcp/);
  assert.equal((await (await s.call('/.well-known/oauth-protected-resource/mcp')).json()).resource, resource);
  assert.equal((await (await s.call('/.well-known/oauth-authorization-server')).json()).issuer, origin);
  assert.equal(
    (await s.post('/oauth/register', { redirect_uris: ['https://other.example.org/callback'] })).status,
    400
  );
  for (const method of ['none', 'client_secret_basic', 'client_secret_post']) {
    const client = await s.register(method);
    assert.equal(client.client_name, 'Claude');
    const flow = await s.begin(client);
    assert.equal((await s.call('/api/consent?request=' + flow.request, {}, alice)).status, 404);
    assert.equal(
      (await s.call('/api/consent?request=' + flow.request, { headers: { cookie: flow.cookie } })).status,
      401
    );
    const info = await s.call('/api/consent?request=' + flow.request, { headers: { cookie: flow.cookie } }, alice);
    assert.deepEqual(
      (await info.json()).accounts.map((a) => a.connection_id),
      ['a1', 'a2']
    );
    assert.equal(
      (await s.call('/api/consent?request=' + flow.request, { headers: { cookie: flow.cookie } }, bob)).status,
      404
    );
    assert.equal((await s.consent(flow, bob, [s.pick('b1', 'messaging.read')])).status, 404);
    assert.equal((await s.consent(flow, alice, [s.pick('b1', 'messaging.read')])).status, 400);
    assert.equal((await s.consent(flow, alice, [s.pick('a1', 'whatsapp.future')])).status, 400);
    const fields = await s.ask(client, flow, alice, [s.pick('a1', 'messaging.read')]);
    assert.equal((await s.consent(flow, alice, [s.pick('a1', 'messaging.read')])).status, 404);
    assert.equal((await s.exchange(client, { ...fields, code_verifier: randomToken() })).status, 400);
    assert.equal((await s.exchange(client, { ...fields, resource: origin + '/different' })).status, 400);
    assert.equal((await s.exchange(client, { ...fields, redirect_uri: callback + '/' })).status, 400);
    if (method !== 'none')
      assert.equal((await s.exchange({ ...client, client_secret: randomToken() }, fields)).status, 401);
    const results = await Promise.all([s.exchange(client, fields), s.exchange(client, fields)]);
    assert.deepEqual(results.map((r) => r.status).sort(), [200, 400]);
  }
});
test('grant isolation, immediate revocation, exact account permissions, safe upstream calls and unlink', async (t) => {
  const s = await setup(t),
    client = await s.register();
  const a = await s.grant(client, alice, [s.pick('a1', 'messaging.read'), s.pick('a2', 'messaging.send')]);
  const b = await s.grant(client, bob, [s.pick('b1', 'messaging.read')]);
  const a2 = await s.grant(client, alice, [s.pick('a1', 'messaging.read')]);
  const tools = async (token) => (await (await s.rpc(token, 'tools/list')).json()).result.tools.map((v) => v.name);
  assert.deepEqual(await tools(b.access_token), [
    'list_inboxes',
    'list_threads',
    'read_thread',
    'search_messages'
  ]);
  assert((await tools(a.access_token)).includes('send_message'));
  const tool = async (token, name, args) =>
    (await (await s.rpc(token, 'tools/call', { name, arguments: args })).json()).result;
  assert.deepEqual(
    (await tool(a.access_token, 'list_inboxes', {})).structuredContent.inboxes.map((i) => i.connection_id),
    ['a1', 'a2']
  );
  const send = { conversation_id: 'opaque-self', text: 'Synthetic', idempotency_key: 'same-intent' };
  for (const [token, name, args] of [
    [a.access_token, 'send_message', { ...send, connection_id: 'a1' }],
    [b.access_token, 'list_threads', { connection_id: 'a1' }],
    [a.access_token, 'read_thread', { connection_id: 'a2', conversation_id: 'opaque-self' }],
    [a2.access_token, 'send_message', { ...send, connection_id: 'a2' }]
  ]) {
    assert.equal(JSON.parse((await tool(token, name, args)).content[0].text).code, 'access_denied');
  }
  assert.equal(s.calls.length, 0);
  const chats = await tool(a.access_token, 'list_threads', { connection_id: 'a1' });
  assert.equal(chats.structuredContent.threads[0].label, 'Message yourself');
  assert.match(chats.structuredContent.history_note, /recent-text index does not import older messages/);
  assert.match(chats.structuredContent.history_note, /missing from this authorization: List joined groups, List communities, List WhatsApp contacts/);
  assert.deepEqual(JSON.parse(chats.content[0].text), chats.structuredContent);
  assert.equal(
    (await tool(a.access_token, 'send_message', { ...send, connection_id: 'a2' })).structuredContent.status,
    'accepted'
  );
  const grants = (await (await s.call('/api/grants', {}, alice)).json()).grants;
  assert.equal(grants.length, 2);
  const id = grants.find((g) => g.connections.length === 2).id;
  assert.equal(s.calls[0].grant, id);
  assert.equal(s.calls[1].grant, id);
  const del = (member, headers) => s.call('/api/grants/' + id, { method: 'DELETE', headers }, member);
  assert.equal((await del(bob, { Origin: origin })).status, 404);
  assert.equal((await del(alice, { Origin: 'https://other.example.org' })).status, 403);
  assert.equal((await del(alice, { Origin: origin })).status, 204);
  assert.equal((await s.rpc(a.access_token, 'tools/list')).status, 401);
  assert((await tools(a2.access_token)).includes('list_threads'));
  await forgetConnection(s.db, alice.google_subject, 'whatsapp', 'a1');
  assert.deepEqual(await tools(a2.access_token), []);
  assert((await tools(b.access_token)).includes('list_threads'));
});
test('refresh token rotation, client binding, token reuse and revocation', async (t) => {
  const s = await setup(t),
    client = await s.register(),
    other = await s.register();
  const issued = await s.grant(client, alice, [s.pick('a1', 'messaging.read')]);
  const data = { grant_type: 'refresh_token', refresh_token: issued.refresh_token, resource };
  assert.equal((await s.exchange(other, data)).status, 400);
  assert.equal((await s.exchange(client, { ...data, scope: 'other' })).status, 400);
  const fresh = await s.exchange(client, data);
  assert.equal(fresh.status, 200);
  const next = await fresh.json();
  assert.notEqual(next.refresh_token, issued.refresh_token);
  assert.equal((await s.rpc(issued.access_token, 'ping')).status, 401);
  assert.equal((await s.rpc(next.access_token, 'ping')).status, 200);
  assert.equal((await s.exchange(client, data)).status, 400);
  assert.equal((await s.rpc(next.access_token, 'ping')).status, 401);
  const revoked = await s.grant(client, alice, [s.pick('a1', 'messaging.read')]);
  assert.equal((await s.exchange(client, { token: revoked.refresh_token }, '/oauth/revoke')).status, 200);
  assert.equal((await s.rpc(revoked.access_token, 'ping')).status, 401);
});
test('stateless MCP modern discovery and legacy initialization, origin and metadata enforcement', async (t) => {
  const s = await setup(t),
    c = await s.register(),
    { access_token: token } = await s.grant(c, alice, [s.pick('a1', 'messaging.read')]);
  const r = await s.rpc(token, 'initialize', {
    protocolVersion: '2025-11-25',
    capabilities: {},
    clientInfo: { name: 'test', version: '1' }
  });
  assert.equal((await r.json()).result.protocolVersion, '2025-11-25');
  const meta = {
    'io.modelcontextprotocol/protocolVersion': '2026-07-28',
    'io.modelcontextprotocol/clientInfo': { name: 'test', version: '1' },
    'io.modelcontextprotocol/clientCapabilities': {}
  };
  const headers = { 'MCP-Protocol-Version': '2026-07-28', 'Mcp-Method': 'server/discover' };
  assert(
    (
      await (await s.rpc(token, 'server/discover', { _meta: meta }, headers)).json()
    ).result.supportedVersions.includes('2026-07-28')
  );
  assert.equal((await s.rpc(token, 'ping', { _meta: meta }, headers)).status, 400);
  assert.equal((await s.rpc(token, 'tools/list', {}, { Origin: 'https://other.example.org' })).status, 403);
  assert.equal((await s.call('/mcp', { headers: { Authorization: 'Bearer ' + token } })).status, 405);
  assert.equal(
    (
      await s.post(
        '/mcp',
        { jsonrpc: '2.0', method: 'notifications/initialized' },
        { authorization: 'Bearer ' + token }
      )
    ).status,
    202
  );
});

test('concurrent refreshes that both observed a current token issue just one usable replacement', async (t) => {
  const s = await setup(t),
    client = await s.register();
  const old = await s.grant(client, alice, [s.pick('a1', 'messaging.read')]);
  let observed = 0,
    release;
  const barrier = new Promise((resolve) => {
    release = resolve;
  });
  // Put the two D1 reads before either CAS transaction. Everything else still uses the real D1 runtime.
  s.env.AUTH = {
    batch: (statements) => s.db.batch(statements),
    prepare(sql) {
      const prepared = s.db.prepare(sql);
      if (!sql.startsWith('SELECT id FROM hub_grants WHERE client_id=? AND resource=? AND refresh_hash=?'))
        return prepared;
      return {
        bind: (...values) => ({
          first: async () => {
            const current = await prepared.bind(...values).first();
            if (++observed === 2) release();
            await barrier;
            return current;
          }
        })
      };
    }
  };
  const data = { grant_type: 'refresh_token', refresh_token: old.refresh_token, resource };
  const pair = await Promise.all([s.exchange(client, data), s.exchange(client, data)]);
  assert.deepEqual(pair.map((r) => r.status).sort(), [200, 400]);
  assert.equal((await s.rpc((await pair.find((r) => r.ok).json()).access_token, 'ping')).status, 200);
});

test('expired and revoked invites lose access; denial and stale browser approvals are terminal', async (t) => {
  const s = await setup(t),
    client = await s.register(),
    flow = await s.begin(client);
  await s.call('/api/consent?request=' + flow.request, { headers: { cookie: flow.cookie } }, alice);
  const denied = await s.consent(flow, alice, [], 'deny');
  assert.equal(denied.status, 200);
  const url = new URL((await denied.json()).redirect);
  assert.equal(url.origin + url.pathname, callback);
  assert.equal(url.searchParams.get('error'), 'access_denied');
  assert.equal(url.searchParams.get('state'), flow.state);
  assert.equal((await s.consent(flow, alice, [s.pick('a1', 'messaging.read')])).status, 404);
  const expired = await s.begin(client);
  await s.db.prepare('UPDATE hub_requests SET expires_at=0 WHERE id=?').bind(expired.request).run();
  assert.equal(
    (await s.call('/api/consent?request=' + expired.request, { headers: { cookie: expired.cookie } }, alice))
      .status,
    404
  );
  const token = await s.grant(client, alice, [s.pick('a1', 'messaging.read')]);
  await s.db.prepare('DELETE FROM invites WHERE google_subject=?').bind(alice.google_subject).run();
  assert.equal((await s.rpc(token.access_token, 'tools/list')).status, 401);
  assert.equal(
    (await s.exchange(client, { grant_type: 'refresh_token', refresh_token: token.refresh_token, resource }))
      .status,
    400
  );
});

// Install two fixtures into this test process only. Neither adapter nor assistant is configured in a deployment.
test('consent, grant enforcement and routing intersect each app with each assistant', async (t) => {
  const notesCallback = 'https://editor.example.org/callback';
  assistants.editor = {
    id: 'editor',
    name: 'Test editor',
    operations: ['list_threads', 'edit_note'],
    redirectUris: [notesCallback]
  };
  const thread = apps.whatsapp.operations.list_threads;
  const editTool = {
    name: 'edit_note',
    description: 'Edit a synthetic note',
    inputSchema: {
      type: 'object',
      required: ['connection_id'],
      properties: { connection_id: { type: 'string' } },
      additionalProperties: false
    },
    outputSchema: {
      type: 'object',
      required: ['status'],
      properties: { status: { const: 'updated' } },
      additionalProperties: false
    }
  };
  apps.notes = {
    id: 'notes',
    capabilities: [
      ...apps.whatsapp.capabilities.filter((cap) => cap.id === 'messaging.read'),
      ...['notes.edit', 'notes.publish', 'notes.delete'].map((id) => ({ id, label: id, description: id }))
    ],
    operations: {
      list_threads: thread,
      edit_note: { required: ['notes.edit', 'notes.publish'], tool: editTool },
      delete_note: { required: ['notes.delete'], tool: { ...editTool, name: 'delete_note' } }
    }
  };
  const notesCalls = [];
  providers.notes = {
    configured: () => true,
    request: async (_env, subject, path, _fetcher, grant, body) => {
      assert.equal(subject, alice.google_subject);
      if (path === '/v1/connections')
        return Response.json({ connections: [{ connection_id: 'a1', label: 'Notes', status: 'ready' }] });
      notesCalls.push({ path, grant, body });
      if (path.endsWith('/list_threads')) return Response.json({ threads: [], history_coverage: 'partial' });
      return Response.json({ status: 'updated' });
    }
  };
  t.after(() => {
    delete assistants.editor;
    delete apps.notes;
    delete providers.notes;
  });
  const s = await setup(t);
  const consentView = async (client) => {
    const flow = await s.begin(client);
    const r = await s.call('/api/consent?request=' + flow.request, { headers: { cookie: flow.cookie } }, alice);
    assert.equal(r.status, 200);
    const body = await r.json();
    return {
      flow,
      common: body.capabilities.map((cap) => cap.id),
      map: Object.fromEntries(
        body.accounts.map((row) => [row.app_id + ':' + row.connection_id, row.capabilities.map((cap) => cap.id)])
      )
    };
  };
  const claude = await s.register();
  const first = await consentView(claude);
  assert.deepEqual(
    first.map['whatsapp:a1'],
    apps.whatsapp.capabilities.map((capability) => capability.id)
  );
  assert.deepEqual(first.map['notes:a1'], ['messaging.read']);
  assert.deepEqual(first.common, ['messaging.read']);
  const editor = await s.register('none', notesCallback);
  const view = await consentView(editor);
  assert.deepEqual(view.map['whatsapp:a1'], ['messaging.read']);
  assert.deepEqual(view.map['notes:a1'], ['messaging.read', 'notes.edit', 'notes.publish']);
  assert.deepEqual(view.common, ['messaging.read']);
  for (const invalid of [
    { app_id: 'notes', connection_id: 'a1', permissions: ['messaging.send'] },
    { app_id: 'notes', connection_id: 'a1', permissions: ['notes.delete'] },
    { app_id: 'whatsapp', connection_id: 'a1', permissions: ['notes.publish'] },
    { app_id: 'whatsapp', connection_id: 'a1', permissions: ['messaging.send'] }
  ])
    assert.equal((await s.consent(view.flow, alice, [invalid])).status, 400);
  const fields = await s.ask(editor, view.flow, alice, [
    { app_id: 'whatsapp', connection_id: 'a1', permissions: ['messaging.read'] },
    { app_id: 'notes', connection_id: 'a1', permissions: ['messaging.read', 'notes.edit', 'notes.publish'] }
  ]);
  const issued = await s.exchange(editor, fields);
  const token = (await issued.json()).access_token;
  const call = async (name, args) =>
    (await (await s.rpc(token, 'tools/call', { name, arguments: args })).json()).result;
  const listed = (await call('list_inboxes', {})).structuredContent.inboxes;
  assert.deepEqual(Object.fromEntries(listed.map((row) => [row.adapter_id, row.connection_id])), {
    notes: 'notes:a1',
    whatsapp: 'a1'
  });
  assert.equal(
    JSON.parse((await call('edit_note', { connection_id: 'a1' })).content[0].text).code,
    'access_denied'
  );
  assert.equal((await call('list_threads', { connection_id: 'a1' })).structuredContent.threads.length, 1);
  assert.equal((await call('list_threads', { connection_id: 'notes:a1' })).structuredContent.threads.length, 0);
  assert.equal((await call('edit_note', { connection_id: 'notes:a1' })).structuredContent.status, 'updated');
  assert.deepEqual(
    s.calls.map((op) => op.connection),
    ['a1']
  );
  assert.deepEqual(
    notesCalls.map((op) => op.path),
    ['/v1/connections/a1/operations/list_threads', '/v1/connections/a1/operations/edit_note']
  );
});

test('WhatsApp directories and receipt evidence require separate exact grants on each account', async (t) => {
  const s = await setup(t),
    client = await s.register();
  const messaging = await s.grant(client, alice, [s.pick('a1', 'messaging.read', 'messaging.send')]);
  const directories = await s.grant(client, alice, [
    s.pick('a1', 'whatsapp.groups_read', 'whatsapp.communities_read', 'whatsapp.contacts_read')
  ]);
  const receipts = await s.grant(client, alice, [s.pick('a1', 'whatsapp.receipts_read')]);
  const caps = ['messaging.read', 'messaging.send', 'whatsapp.groups_read', 'whatsapp.receipts_read'];
  const combined = await s.grant(client, alice, [
    s.pick('a1', ...caps),
    s.pick('a2', 'messaging.send', 'whatsapp.contacts_read')
  ]);
  const tool = async (grant, name, args) =>
    (await (await s.rpc(grant.access_token, 'tools/call', { name, arguments: args })).json()).result;
  const tools = async (grant) =>
    (await (await s.rpc(grant.access_token, 'tools/list')).json()).result.tools.map((entry) => entry.name);
  const denied = async (grant, name, arguments_) => {
    const result = await tool(grant, name, arguments_);
    assert.equal(result.isError, true);
    assert.equal(JSON.parse(result.content[0].text).code, 'access_denied');
  };
  const account = { connection_id: 'a1' };
  const destination = { ...account, conversation_id: 'wdg.synthetic' };
  const send = { ...destination, text: 'Synthetic', idempotency_key: 'one' };
  const receipt = { ...destination, message_id: 'known' };
  assert.deepEqual(await tools(messaging), [
    'list_inboxes',
    'list_threads',
    'read_thread',
    'search_messages',
    'send_message'
  ]);
  assert.deepEqual(await tools(directories), [
    'list_inboxes',
    'whatsapp_list_communities',
    'whatsapp_list_contacts',
    'whatsapp_list_groups'
  ]);
  assert.deepEqual(await tools(receipts), ['get_message_receipt', 'list_inboxes']);
  for (const name of ['whatsapp_list_groups', 'whatsapp_list_contacts', 'whatsapp_list_communities'])
    await denied(messaging, name, account);
  await denied(messaging, 'get_message_receipt', receipt);
  await denied(messaging, 'send_message', send);
  await denied(messaging, 'read_thread', destination);
  await denied(directories, 'read_thread', destination);
  await denied(directories, 'send_message', send);
  await denied(receipts, 'get_message_receipt', receipt);
  await denied(receipts, 'read_thread', destination);
  await denied(receipts, 'send_message', send);
  await denied(combined, 'send_message', { ...send, conversation_id: 'wdc.other-account' });
  await denied(combined, 'send_message', { ...send, conversation_id: 'wdm.community' });
  await denied(combined, 'send_message', { ...send, conversation_id: 'wdunknown.invalid' });
  assert.equal(s.calls.length, 0);
  assert.equal(
    (await tool(directories, 'whatsapp_list_groups', account)).structuredContent.items[0].id,
    'wdg.synthetic'
  );
  assert.equal(
    (await tool(directories, 'whatsapp_list_communities', account)).structuredContent.items[0].id,
    'wdm.synthetic'
  );
  assert.equal(
    (await tool(directories, 'whatsapp_list_contacts', account)).structuredContent.items[0].id,
    'wdc.synthetic'
  );
  assert.equal(
    (await tool(receipts, 'get_message_receipt', { ...receipt, conversation_id: 'canonical' })).structuredContent
      .state,
    'unknown'
  );
  assert.equal((await tool(combined, 'get_message_receipt', receipt)).structuredContent.coverage, 'partial');
  assert.equal((await tool(combined, 'read_thread', destination)).structuredContent.history_coverage, 'partial');
  assert.equal((await tool(combined, 'send_message', send)).structuredContent.status, 'accepted');
  assert.equal(
    (await tool(combined, 'send_message', { ...send, connection_id: 'a2', conversation_id: 'wdc.target' }))
      .structuredContent.status,
    'accepted'
  );
  assert.deepEqual(
    s.calls.map((call) => call.directoryCapability),
    [
      null,
      null,
      null,
      null,
      'whatsapp.groups_read',
      'whatsapp.groups_read',
      'whatsapp.groups_read',
      'whatsapp.contacts_read'
    ]
  );
  const stored = (await (await s.call('/api/grants', {}, alice)).json()).grants.find(
    (grant) => grant.connections.length === 2
  );
  const enabled = stored.connections.find((row) => row.connection_id === 'a1');
  assert.deepEqual(new Set(enabled.capabilities.map((cap) => cap.id)), new Set(caps));
  assert(enabled.capabilities.every((cap) => cap.label && cap.description));
  assert(!enabled.capabilities.some((cap) => cap.id === 'whatsapp.contacts_read'));
});

test('coverage describes connector limits and per-account access without reading account content', async (t) => {
  const s = await setup(t),
    client = await s.register();
  const granted = await s.grant(client, alice, [
    s.pick('a1', 'messaging.read'),
    s.pick('a2', 'whatsapp.groups_read')
  ]);
  const call = async (args) =>
    (await (await s.rpc(granted.access_token, 'tools/call', { name: 'list_inboxes', arguments: args })).json())
      .result;
  const basic = await call({});
  const noCoverage = await call({ include_coverage: false });
  assert.deepEqual(noCoverage.structuredContent, basic.structuredContent);
  assert(!basic.structuredContent.inboxes.some((row) => Object.hasOwn(row, 'coverage')));
  const expanded = await call({ include_coverage: true });
  assert(matches(expanded.structuredContent, discoveryTool.outputSchema));
  assert.deepEqual(JSON.parse(expanded.content[0].text), expanded.structuredContent);
  const [read, groups] = ['a1', 'a2'].map((id) =>
    expanded.structuredContent.inboxes.find((row) => row.connection_id === id)
  );
  const byId = (row, id) => row.coverage.find((feature) => feature.id === id);
  assert.deepEqual(byId(read, 'read_text').allowed_operations, ['list_threads', 'read_thread', 'search_messages']);
  assert.deepEqual(byId(read, 'groups').allowed_operations, []);
  assert.equal(byId(read, 'groups').support, 'supported');
  assert.deepEqual(byId(groups, 'groups').allowed_operations, ['whatsapp_list_groups']);
  assert.deepEqual(byId(groups, 'read_text').allowed_operations, []);
  for (const id of ['old_history', 'media', 'community_groups', 'quoted_replies', 'reactions', 'polls', 'channels', 'calls']) {
    assert.ok(['partial', 'supported'].includes(byId(read, id).support));
    assert.deepEqual(byId(read, id).allowed_operations, []);
  }
  for (const id of ['chat_pins', 'message_pins', 'status_updates']) {
    assert.equal(byId(read, id).support, 'partial');
    assert.deepEqual(byId(read, id).allowed_operations, []);
  }
  assert.equal(byId(read, 'direct_chats').support, 'partial');
  assert.deepEqual(byId(read, 'contacts').operations, ['whatsapp_list_contacts']);
  assert.deepEqual(byId(read, 'receipts').operations, ['get_message_receipt', 'whatsapp_history_details']);
  assert.equal((await call({ include_coverage: 'true' })).isError, true);
  assert.equal(s.calls.length, 0);
  const mixed = await s.grant(client, alice, [
    s.pick('a1', 'messaging.read', 'whatsapp.groups_read'),
    s.pick('a2', 'messaging.read', 'whatsapp.contacts_read')
  ]);
  for (const [id, authorized, missing] of [
    ['a1', 'whatsapp_list_groups', 'List communities, List WhatsApp contacts'],
    ['a2', 'whatsapp_list_contacts', 'List joined groups, List communities']
  ]) {
    const result = (await (await s.rpc(mixed.access_token, 'tools/call', {
      name: 'list_threads', arguments: { connection_id: id }
    })).json()).result;
    assert.ok(result.structuredContent.history_note.includes('authorized tools on this account: ' + authorized + '.'));
    assert.ok(result.structuredContent.history_note.includes('missing from this authorization: ' + missing + '.'));
  }
});

test('coverage registration rejects duplicate IDs, invalid support states and unknown operation references', () => {
  const example = {
    id: 'sample',
    operations: { read_doc: {} },
    coverage: [{ id: 'docs', support: 'partial', operations: ['read_doc'] }]
  };
  assert.deepEqual(validateCoverage(example), example.coverage);
  assert.equal(validateCoverage({ id: 'older', operations: {} }), undefined);
  const [feature] = example.coverage;
  for (const coverage of [
    [feature, feature],
    [{ ...feature, support: 'unavailable' }],
    [{ ...feature, operations: [] }],
    [{ ...feature, support: 'future' }],
    [{ ...feature, operations: ['does_not_exist'] }]
  ])
    assert.throws(() => validateCoverage({ ...example, coverage }), /Invalid feature coverage/);
});

test('Status observations, message-pin observations, chat settings and receipts are independent', async (t) => {
  const s = await setup(t),
    client = await s.register(),
    account = { connection_id: 'a1' };
  const knownChat = { ...account, conversation_id: 'local-chat' };
  const cases = [
    ['whatsapp.status_activity_read', 'whatsapp_list_status_activity', account],
    ['whatsapp.pins_read', 'whatsapp_list_observed_pins', knownChat],
    ['whatsapp.chat_settings_read', 'whatsapp_get_chat_settings', knownChat],
    ['whatsapp.receipts_read', 'get_message_receipt', { ...knownChat, message_id: 'local-message' }]
  ];
  const call = async (token, name, args) =>
    (await (await s.rpc(token, 'tools/call', { name, arguments: args })).json()).result;
  const old = await s.grant(client, alice, [s.pick('a1', 'messaging.read', 'messaging.send')]);
  for (const [, name, args] of cases) assert.equal((await call(old.access_token, name, args)).isError, true);
  assert.equal(s.calls.length, 0);
  for (const [cap, name, args] of cases) {
    const grant = await s.grant(client, alice, [s.pick('a1', cap)]),
      token = grant.access_token;
    const tools = (await (await s.rpc(token, 'tools/list')).json()).result.tools.map((tool) => tool.name);
    assert.deepEqual(new Set(tools), new Set(['list_inboxes', name]));
    assert.equal((await call(token, name, args)).isError, undefined);
    for (const [, other, otherArgs] of cases.filter((other) => other[1] !== name)) {
      assert.equal((await call(token, other, otherArgs)).isError, true);
    }
    assert.equal((await call(token, 'read_thread', knownChat)).isError, true);
    assert.equal(
      (await call(token, 'send_message', { ...knownChat, text: 'Synthetic', idempotency_key: 'test' })).isError,
      true
    );
    if (args.conversation_id)
      assert.equal((await call(token, name, { ...args, conversation_id: 'wdg.target' })).isError, true);
  }
  assert.equal(s.calls.length, 4);
  const schema = apps.whatsapp.operations.whatsapp_list_status_activity.tool.outputSchema;
  const item = { id: 'one', observed_at: '2026-12-01T10:00:15Z', expires_at: '2026-12-01T10:04:00Z' };
  const specimen = {
    coverage: 'partial',
    watch_started_at: '2026-12-01T10:00:00Z',
    watch_expires_at: '2026-12-01T10:05:00Z',
    items: []
  };
  assert(matches(specimen, schema));
  assert.equal(matches({ ...specimen, items: [{ ...item, text: 'unexpected personal content' }] }, schema), false);
  assert.equal(matches({ ...specimen, items: Array.from({ length: 17 }, () => item) }, schema), false);
});

test('only fresh read permission on the same account enables matching observed pins to indexed messages', async (t) => {
  const s = await setup(t),
    client = await s.register();
  const both = await s.grant(client, alice, [
    s.pick('a1', 'whatsapp.pins_read', 'messaging.read'),
    s.pick('a2', 'whatsapp.pins_read')
  ]);
  const op = 'whatsapp_list_observed_pins';
  const invoke = (connection, name = op) =>
    s.rpc(
      both.access_token,
      'tools/call',
      { name, arguments: { connection_id: connection, conversation_id: 'opaque-chat' } },
      { 'X-MCPicnic-Message-Read': '1' }
    );
  await invoke('a2');
  await invoke('a1');
  await invoke('a1', 'read_thread');
  assert.deepEqual(
    s.calls.map((call) => call.messageRead),
    [null, '1', null]
  );
  await s.db
    .prepare('UPDATE hub_connections SET permissions=? WHERE connection_id=?')
    .bind(JSON.stringify(['whatsapp.pins_read']), 'a1')
    .run();
  await invoke('a1');
  assert.equal(s.calls.at(-1).messageRead, null);
});

test('an explicit all-actions grant discovers registered tools for its own account and can transfer media beyond the ordinary text limit', async (t) => {
  const s = await setup(t);
  const client = await s.register();
  const caps = apps.whatsapp.capabilities.map(cap => cap.id);
  const full = await s.grant(client, alice, [s.pick('a1', ...caps), s.pick('a2', 'messaging.read')]);
  const listed = (await (await s.rpc(full.access_token, 'tools/list')).json()).result.tools;
  assert.deepEqual(listed.map(tool => tool.name).sort(), ['list_inboxes', ...Object.keys(apps.whatsapp.operations)].sort());
  for (const tool of listed.filter(tool => tool.name !== 'list_inboxes')) {
    assert.ok(tool.inputSchema.required.includes('connection_id'));
    assert.equal(tool.inputSchema.additionalProperties, false);
    assert.equal(JSON.stringify(tool).includes('"$ref"'), false);
  }
  const call = async (name, args) => (await (await s.rpc(full.access_token,'tools/call',{name,arguments:args})).json()).result;
  const other = await call('whatsapp_search_history',{connection_id:'a2',query:'picnic'});
  assert.equal(other.isError,true);
  const history = await call('whatsapp_search_history',{connection_id:'a1',query:'picnic'});
  assert.equal(history.structuredContent.sync_state,'pending');
  assert.equal(history.structuredContent.history_note,undefined);
  const status = await call('whatsapp_list_statuses',{connection_id:'a1'});
  assert.equal(status.structuredContent.snapshot_state,'not_requested');
  const unsafeRef = await call('whatsapp_list_group_members',{connection_id:'a2',target_id:'wdg.foreign'});
  assert.equal(unsafeRef.isError,true);
  const request = {connection_id:'a1',conversation_id:'chat',message_id:'item'};
  const media = await call('whatsapp_download_media',request);
  assert.equal(media.content[0].type,'image');
  const sent = await call('whatsapp_send_media',{connection_id:'a1',conversation_id:'chat',media_type:'image',mime_type:'image/png',data_base64:'A'.repeat(110000),idempotency_key:'once'});
  assert.equal(sent.structuredContent.status,'accepted');
});

test('the read-only shortcut exposes exactly the authorized read tools from the grouped WhatsApp catalog', async (t) => {
  const s = await setup(t);
  const client = await s.register();
  const flow = await s.begin(client);
  const response = await s.call('/api/consent?request=' + flow.request, { headers: { cookie: flow.cookie } }, alice);
  const [account] = (await response.json()).accounts;
  assert.ok(account.capabilities.every(cap => cap.group));
  assert.equal(new Set(account.capabilities.map(cap => cap.group)).size, 8);
  const reads = account.read_only_permissions;
  assert.ok(reads.includes('whatsapp.history_read'));
  assert.ok(!reads.includes('messaging.send'));
  const grant = await s.grant(client, alice, [s.pick(account.connection_id, ...reads)]);
  const listed = (await (await s.rpc(grant.access_token, 'tools/list')).json()).result.tools;
  assert.ok(listed.every(tool => tool.annotations.readOnlyHint === true));
  assert.deepEqual(listed.map(tool => tool.name).sort(), ['list_inboxes', ...Object.entries(apps.whatsapp.operations)
    .filter(([,op]) => op.tool.annotations.readOnlyHint).map(([name]) => name)].sort());
});

test('cached WhatsApp tool names surface authorized history, phone-only chats and sync outcomes', async t => {
  const older = { message_id: 'old', conversation_id: 'family', sender: 'Test', timestamp: '2024-10-01T12:00:00Z', text: 'train tickets' };
  let state = 'pending';
  let fromPairing = false;
  const s = await setup(t, (name, args) => {
    if (name === 'whatsapp_list_history_chats' && state === 'service-error')
      return Response.json({code:'not_found'}, {status:404});
    if (name === 'whatsapp_list_history_chats') return Response.json({
      threads: state === 'received' ? [{conversation_id: 'family', label: 'Family'}] : [],
      history_coverage: 'partial', sync_state: state,
      ...(fromPairing && { history_source: 'pairing_import', request_scope: 'none' })
    });
    if (name === 'read_thread' && args.conversation_id === 'family')
      return Response.json({ code: 'not_found' }, {status: 404});
    if (['whatsapp_search_history', 'whatsapp_read_history'].includes(name)) return Response.json({
      messages: state === 'received' ? [older] : [], sync_state: state, history_coverage: 'partial',
      ...(args.query === 'train' && !args.cursor && { next_cursor: 'signed.page' })
    });
  });
  const client = await s.register();
  const grant = await s.grant(client, alice, [
    s.pick('a1', 'messaging.read', 'whatsapp.history_read'), s.pick('a2', 'messaging.read')
  ]);
  const call = async (name, args = {}) => (await (await s.rpc(grant.access_token, 'tools/call', {
    name, arguments: { connection_id: 'a1', ...args }
  })).json()).result;
  assert.match((await call('list_threads')).structuredContent.history_note, /pending/);
  state = 'received';
  const list = (await call('list_threads')).structuredContent;
  assert.deepEqual(list.threads.map(row => row.label), ['Message yourself', 'Family']);
  assert.equal((await call('read_thread', {conversation_id:'family'})).structuredContent.messages[0].text, older.text);
  const page = (await call('search_messages', {query:'train'})).structuredContent;
  assert.deepEqual(page.messages, [older]);
  assert.equal(page.next_cursor, 'phone:signed.page');
  const before = s.calls.length;
  await call('search_messages', {query:'train', cursor:page.next_cursor});
  assert.deepEqual(s.calls.slice(before).map(c => [c.name, c.args.cursor]), [['whatsapp_search_history', 'signed.page']]);
  const full = (await call('list_threads', {limit:1})).structuredContent;
  assert.equal(full.next_cursor, 'phone:');
  assert.deepEqual((await call('list_threads', {cursor:full.next_cursor})).structuredContent.threads.map(row=>row.label), ['Family']);
  fromPairing = true;
  assert.match((await call('list_threads', {cursor:'phone:'})).structuredContent.history_note, /saved pairing history/);
  fromPairing = false;
  for (state of ['timed_out', 'failed'])
    assert.match((await call('list_threads', {cursor:'phone:'})).structuredContent.history_note, /coverage is unknown/);
  state = 'service-error';
  const partial = (await call('list_threads')).structuredContent;
  assert.equal(partial.threads[0].label, 'Message yourself');
  assert.match(partial.history_note, /lookup did not succeed/);
  const restricted = s.calls.length;
  assert.equal((await call('list_threads', {connection_id:'a2'})).structuredContent.threads.length, 1);
  assert.ok((await call('list_threads', {connection_id:'a2',cursor:'phone:'})).isError);
  assert.deepEqual(s.calls.slice(restricted).map(c => c.name), ['list_threads']);
});

test('narrowing an account grant during a recent read blocks the follow-up phone request', async t => {
  const s = await setup(t, async name => {
    if (name === 'list_threads') {
      await s.db.prepare('UPDATE hub_connections SET permissions=? WHERE connection_id=?')
        .bind(JSON.stringify(['messaging.read']), 'a1').run();
    }
  });
  const grant = await s.grant(await s.register(), alice, [s.pick('a1', 'messaging.read', 'whatsapp.history_read')]);
  const call = await s.rpc(grant.access_token, 'tools/call', {name:'list_threads', arguments:{connection_id:'a1'}});
  const result = (await call.json()).result;
  assert.equal(JSON.parse(result.content[0].text).code, 'access_denied');
  assert.deepEqual(s.calls.map(c => c.name), ['list_threads']);
});

test('a timed-out phone lookup offers the joined-group directory only when that account allows it', async t => {
  const s = await setup(t, (name, args) => {
    if (name === 'whatsapp_list_history_chats')
      return Response.json({threads:[],history_coverage:'partial',sync_state:'timed_out'});
    if (name === 'whatsapp_list_groups')
      return Response.json({items:[{id:'wdg.synthetic',label:'Cycling'}],...(!args.cursor && {next_cursor:'signed.page'})});
  });
  const client = await s.register();
  const grant = await s.grant(client, alice, [
    s.pick('a1','messaging.read','whatsapp.history_read','whatsapp.groups_read'),
    s.pick('a2','messaging.read','whatsapp.history_read')
  ]);
  const list = async (connection_id,cursor) => (await (await s.rpc(grant.access_token, 'tools/call', {
    name:'list_threads', arguments:{connection_id,cursor}
  })).json()).result;
  assert.match((await list('a1','phone:')).structuredContent.history_note, /groups:/);
  assert.doesNotMatch((await list('a2','phone:')).structuredContent.history_note, /groups:/);
  const result = (await list('a1','groups:')).structuredContent;
  assert.deepEqual(result.threads,[{conversation_id:'wdg.synthetic',label:'Cycling'}]);
  assert.match(result.history_note,/Membership/);
  await list('a1',result.next_cursor);
  assert.equal(s.calls.at(-1).args.cursor,'signed.page');
  const count = s.calls.length;
  assert.equal((await list('a2','groups:')).isError,true);
  assert.equal(s.calls.length,count);
});

test('a phone-history call can use an indexed message as an anchor only with recent-message access on that account', async t => {
  const s = await setup(t, name => name === 'whatsapp_read_history'
    ? Response.json({messages:[],history_coverage:'partial',sync_state:'pending'}) : undefined);
  const grant = await s.grant(await s.register(), alice, [
    s.pick('a1','messaging.read','whatsapp.history_read'), s.pick('a2','whatsapp.history_read')
  ]);
  for (const [connection_id, header] of [['a1','1'], ['a2',null]]) {
    const response = await s.rpc(grant.access_token, 'tools/call', {
      name:'whatsapp_read_history', arguments:{connection_id,conversation_id:'sample'}
    });
    assert.equal((await response.json()).result.structuredContent.sync_state,'pending');
    assert.equal(s.calls.at(-1).messageRead,header);
  }
});

test('contact-name lookup and chat-only history reach the adapter with the same contact handle', async t => {
  const s = await setup(t, (name) => {
    if (name === 'whatsapp_list_contacts') return Response.json({ items: [{id:'wdc.fixture', label:'Example Contact'}] });
    if (name === 'read_thread') return Response.json({messages:[],history_coverage:'partial'});
    if (name === 'whatsapp_read_history') return Response.json({messages:[],history_coverage:'partial',sync_state:'not_requested',request_scope:'none',send_status:'not_sent',anchor_status:'unavailable'});
  });
  const grant = await s.grant(await s.register(), alice, [s.pick('a1','messaging.read','whatsapp.contacts_read','whatsapp.history_read')]);
  const call = async (name, args) => (await (await s.rpc(grant.access_token, 'tools/call', {name,arguments:{connection_id:'a1',...args}})).json()).result;
  const contact = await call('whatsapp_list_contacts', {exact_name:'Example Contact'});
  assert.equal(s.calls.at(-1).args.exact_name, 'Example Contact');
  const before = s.calls.length;
  const result = await call('read_thread', {conversation_id:contact.structuredContent.items[0].id, chat_only:true});
  assert.deepEqual(result.structuredContent.messages, []);
  assert.match(result.structuredContent.history_note, /No phone history request was sent/);
  assert.deepEqual(s.calls.slice(before).map(c=>[c.name,c.args.conversation_id,c.args.chat_only]), [
    ['read_thread','wdc.fixture',true], ['whatsapp_read_history','wdc.fixture',true]
  ]);
});

test('a cached thread read reports which request WhatsApp acknowledged, including account fallback', async t => {
  let scope = 'chat';
  let anchor = 'used';
  let phoneStatus;
  const s = await setup(t, name => name === 'whatsapp_read_history' ? Response.json({
    messages: [], history_coverage: 'partial', sync_state: 'pending',
    request_scope: scope, anchor_status: anchor, send_status: 'acknowledged', ...(phoneStatus && {provider_history_status:phoneStatus})
  }) : undefined);
  const grant = await s.grant(await s.register(), alice, [s.pick('a1', 'messaging.read', 'whatsapp.history_read')]);
  const read = async () => (await (await s.rpc(grant.access_token, 'tools/call', {
    name: 'read_thread', arguments: {connection_id: 'a1', conversation_id: 'one', cursor: 'phone:'}
  })).json()).result.structuredContent.history_note;
  assert.match(await read(), /specific chat.*acknowledged.*does not confirm a reply/);
  anchor = 'not_required';
  assert.match(await read(), /specific WhatsApp contact without a prior message/);
  phoneStatus = 'more_on_phone_access_denied';
  assert.match(await read(), /more messages exist on the phone but this linked device cannot access them/);
  phoneStatus = undefined;
  scope = 'account';
  anchor = 'unavailable';
  assert.match(await read(), /account-wide snapshot.*No chat-specific request/);
});

test('delayed WhatsApp history returns three texts in one cached tool call and checks access again before release', async t => {
  const messages = [3, 2, 1].map(n => ({
    message_id: 'old' + n, conversation_id: 'group', sender: 'Fixture',
    timestamp: '2026-10-01T12:00:0' + n + 'Z', text: 'Earlier text ' + n
  }));
  let narrow = false;
  const s = await setup(t, async name => {
    if (name !== 'whatsapp_read_history') return;
    await new Promise(resolve => setTimeout(resolve, 20));
    if (narrow) await s.db.prepare('UPDATE hub_connections SET permissions=? WHERE connection_id=?')
      .bind(JSON.stringify(['messaging.read']), 'a1').run();
    return Response.json({messages, history_coverage:'partial', sync_state:'received', request_scope:'chat', send_status:'acknowledged'});
  });
  const grant = await s.grant(await s.register(), alice, [s.pick('a1','messaging.read','whatsapp.history_read')]);
  const read = async () => (await (await s.rpc(grant.access_token, 'tools/call', {
    name:'read_thread', arguments:{connection_id:'a1', conversation_id:'group', cursor:'phone:', limit:3}
  })).json()).result;
  assert.deepEqual((await read()).structuredContent.messages, messages);
  assert.equal(s.calls.length, 1);
  assert.equal(s.calls[0].historyWait, '1');
  narrow = true;
  const restricted = await read();
  assert.equal(JSON.parse(restricted.content[0].text).code, 'access_denied');
  assert.equal(restricted.structuredContent, undefined);
});

test('every WhatsApp tool routes a provider refusal through MCP, while a read-only grant blocks every mutation before dispatch', async t => {
  const s = await setup(t, () => Response.json({code:'provider_forbidden'}, {status:403}));
  const entries = Object.entries(apps.whatsapp.operations);
  const client = await s.register();
  const flow = await s.begin(client);
  const preview = await s.call('/api/consent?request=' + flow.request, {headers:{cookie:flow.cookie}}, alice);
  const [account] = (await preview.json()).accounts;
  const grant = await s.grant(client, alice, [
    s.pick('a1', ...account.capabilities.map(cap => cap.id)),
    s.pick('a2', ...account.read_only_permissions)
  ]);
  const values = {
    query:'fixture', conversation_id:'chat', text:'Example', idempotency_key:'example', message_id:'message',
    target_id:'fixture', item_id:'item', mime_type:'image/png', data_base64:'YQ==', target_conversation_id:'other',
    emoji:'🙂', question:'Which?', options:['One','Two'], max_choices:1, display_name:'Fixture', phone_number:'+15550100100',
    latitude:1, longitude:2, starred:true, duration_hours:24, title:'Fixture', starts_at:'2026-12-20T12:00:00Z'
  };
  for (const [name, {tool}] of entries) {
    const {properties, required} = tool.inputSchema;
    const args = {connection_id:'a1'};
    for (const key of required.filter(k => k !== 'connection_id')) {
      args[key] = properties[key].enum?.[0] ?? values[key];
      assert.notEqual(args[key], undefined, name + ' fixture missing ' + key);
    }
    const call = async () => (await (await s.rpc(grant.access_token,'tools/call',{name,arguments:args})).json()).result;
    const before = s.calls.length;
    assert.equal(JSON.parse((await call()).content[0].text).code,'provider_forbidden',name);
    assert.deepEqual(s.calls.slice(before).map(c => c.name),[name],name);
    if (!tool.annotations.readOnlyHint) {
      args.connection_id = 'a2';
      assert.equal(JSON.parse((await call()).content[0].text).code,'access_denied',name);
      assert.equal(s.calls.length,before+1,name);
    }
  }
});

test('targeted rich and detail requests negotiate wait and discard a result when the grant changes in flight', async t => {
  let revoke = false;
  const s = await setup(t, async name => {
    if (revoke) await s.db.prepare('UPDATE hub_connections SET permissions=? WHERE connection_id=?')
      .bind(JSON.stringify(['messaging.read']), 'a1').run();
    if (name === 'whatsapp_request_history_items') return Response.json({history_coverage:'partial',sync_state:'received'});
    return Response.json({history_coverage:'partial',sync_state:'received',observed_at:'2026-01-01T00:00:00Z',chats:[],messages:[]});
  });
  const client = await s.register();
  for (const name of ['whatsapp_request_history_items','whatsapp_history_details']) {
    const permissions = [...new Set([...apps.whatsapp.operations[name].required,'messaging.read'])];
    const grant = await s.grant(client,alice,[s.pick('a1',...permissions)]);
    const read = async () => (await (await s.rpc(grant.access_token,'tools/call',{name,arguments:{connection_id:'a1',conversation_id:'chat'}})).json()).result;
    revoke = false;
    assert.equal((await read()).structuredContent.sync_state,'received');
    assert.equal(s.calls.at(-1).historyWait,'1');
    if (name === 'whatsapp_history_details') assert.equal(s.calls.at(-1).messageRead,'1');
    revoke = true;
    assert.equal(JSON.parse((await read()).content[0].text).code,'access_denied');
  }
});

test('saved contact reference is optional, account-scoped and rechecked after a rich-history call', async t => {
  const op='whatsapp_request_history_items', required=apps.whatsapp.operations[op].required;
  let narrow=false;
  const s=await setup(t, async name => {
    if (name !== op) return;
    if (narrow) await s.db.prepare('UPDATE hub_connections SET permissions=? WHERE connection_id=?')
      .bind(JSON.stringify(required),'a1').run();
    return Response.json({history_coverage:'partial',sync_state:'received'});
  });
  const grant=await s.grant(await s.register(),alice,[
    s.pick('a1',...required,'whatsapp.contacts_read'),s.pick('a2',...required)
  ]);
  const call=async id => (await (await s.rpc(grant.access_token,'tools/call',{
    name:op, arguments:{connection_id:id,conversation_id:'synthetic-conversation'}
  })).json()).result;
  assert.equal((await call('a1')).structuredContent.sync_state,'received');
  assert.equal(s.calls.at(-1).contactRef,'1');
  assert.equal((await call('a2')).structuredContent.sync_state,'received');
  assert.equal(s.calls.at(-1).contactRef,null);
  narrow=true;
  assert.equal(JSON.parse((await call('a1')).content[0].text).code,'access_denied');
  narrow=false;
  assert.equal((await call('a1')).structuredContent.sync_state,'received');
  assert.equal(s.calls.at(-1).contactRef,null);
});

test('rich item follow-up windows require current historical and directory permission on the same account', async t => {
  const name='whatsapp_list_message_items';
  const base=['messaging.read','whatsapp.message_items_read'];
  let narrow=null;
  const s=await setup(t, async op => {
    if (op !== name) return;
    if (narrow) await s.db.prepare('UPDATE hub_connections SET permissions=? WHERE connection_id=?')
      .bind(JSON.stringify(narrow),'a1').run();
    return Response.json({items:[],coverage:'partial'});
  });
  const all=[...base,'whatsapp.history_read','whatsapp.contacts_read'];
  const grant=await s.grant(await s.register(),alice,[s.pick('a1',...all),s.pick('a2',...base)]);
  const call=async connection_id => (await (await s.rpc(grant.access_token,'tools/call',{
    name,arguments:{connection_id,conversation_id:'synthetic'}
  },{'X-MCPicnic-Contact-Reference':'1','X-MCPicnic-History-Read':'1'})).json()).result;
  await call('a2');
  assert.equal(s.calls.at(-1).contactRef,null);
  assert.equal(s.calls.at(-1).historyRef,null);
  for (const cap of ['whatsapp.contacts_read','whatsapp.history_read']) {
    await s.db.prepare('UPDATE hub_connections SET permissions=? WHERE connection_id=?')
      .bind(JSON.stringify(all),'a1').run();
    narrow=all.filter(x=>x!==cap);
    assert.equal(JSON.parse((await call('a1')).content[0].text).code,'access_denied');
    assert.equal(s.calls.at(-1).contactRef,'1');
    assert.equal(s.calls.at(-1).historyRef,'1');
  }
});

test('empty first phone chat page offers the same account’s independently authorized recent index', async (t) => {
  const indexed = [{ conversation_id: 'group', label: 'Indexed group' }];
  let state = 'pending';
  const s = await setup(t, (name) => {
    if (name === 'whatsapp_list_history_chats')
      return Response.json({threads: [], sync_state: state, history_coverage: 'partial'});
    if (name === 'list_threads')
      return Response.json({threads: indexed, next_cursor: 'recent.page', history_coverage: 'partial'});
  });
  const grant = await s.grant(await s.register(), alice, [
    s.pick('a1', 'messaging.read', 'whatsapp.history_read'), s.pick('a2', 'whatsapp.history_read')
  ]);
  const call = async (name, args) => (await (await s.rpc(grant.access_token, 'tools/call', {
    name, arguments: {connection_id: 'a1', limit: 3, ...args}
  })).json()).result.structuredContent;
  for (state of ['pending', 'timed_out', 'failed', 'received']) {
    for (const [name, args] of [['whatsapp_list_history_chats', {}], ['list_threads', {cursor:'phone:'}]]) {
      const page = await call(name, args);
      assert.deepEqual(page.threads, []);
      assert.deepEqual(page.indexed_page.threads, indexed);
      assert.equal(page.indexed_page.next_cursor, 'recent.page');
      assert.equal(page.next_cursor, undefined);
      assert.match(page.indexed_page.note, /full chat list is unknown/);
      assert.equal(s.calls.at(-1).args.limit, 3);
      assert.equal(s.calls.at(-1).args.cursor, undefined);
    }
  }
  const count = s.calls.length;
  assert.equal((await call('whatsapp_list_history_chats', {connection_id:'a2'})).indexed_page, undefined);
  assert.equal((await call('list_threads', {cursor:'phone:signed.page'})).indexed_page, undefined);
  assert.deepEqual(s.calls.slice(count).map(c => c.name), ['whatsapp_list_history_chats','whatsapp_list_history_chats']);
});

test('Status and call tools explain snapshot outcomes independently of observed items', async t => {
  let state;
  const s = await setup(t, () => Response.json({items: [], snapshot_state: state, coverage:'partial'}));
  const grant = await s.grant(await s.register(), alice, [s.pick('a1', ...apps.whatsapp.capabilities.map(cap => cap.id))]);
  for (const [name, listTool] of [['whatsapp_fetch_status_snapshot','whatsapp_list_statuses'], ['whatsapp_fetch_call_snapshot','whatsapp_list_calls']]) {
    for (const [snapshot, note] of Object.entries({
      not_requested: /No historical snapshot request/, requested: new RegExp(listTool),
      received: /bundle arrived/, timed_out: /window elapsed/, failed: /could not complete/
    })) {
      state = snapshot;
      const result = (await (await s.rpc(grant.access_token, 'tools/call', {name, arguments:{connection_id:'a1'}})).json()).result;
      assert.deepEqual(result.structuredContent.items, []);
      assert.equal(result.structuredContent.snapshot_state, state);
      assert.match(result.structuredContent.snapshot_note, note);
    }
  }
});

test('indexed chat supplement is discarded when recent-message access changes during the read', async t => {
  const s = await setup(t, async name => {
    if (name === 'whatsapp_list_history_chats')
      return Response.json({threads: [], sync_state: 'pending', history_coverage: 'partial'});
    if (name === 'list_threads') {
      await s.db.prepare('UPDATE hub_connections SET permissions=? WHERE connection_id=?')
        .bind(JSON.stringify(['whatsapp.history_read']), 'a1').run();
      return Response.json({threads: [{conversation_id:'private',label:'Fixture'}], history_coverage:'partial'});
    }
  });
  const grant = await s.grant(await s.register(), alice, [s.pick('a1','messaging.read','whatsapp.history_read')]);
  const reply = (await (await s.rpc(grant.access_token,'tools/call',{
    name:'whatsapp_list_history_chats', arguments:{connection_id:'a1'}
  })).json()).result;
  assert.equal(reply.structuredContent, undefined);
  assert.equal(JSON.parse(reply.content[0].text).code, 'access_denied');
});

test('group reads expose only bounded provider reasons without speculating about the member role', async t => {
  const cases = [
    ['whatsapp_list_community_members', 'provider_forbidden', 'forbidden', /403/],
    ['whatsapp_list_join_requests', 'provider_request_rejected', 'not_allowed', /405/],
    ['whatsapp_get_group_invite', 'provider_forbidden', 'invite_permission', /invite link/],
    ['whatsapp_get_group_invite', 'provider_forbidden', 'not_participating', /not participating/],
    ['whatsapp_get_group_invite', 'provider_forbidden', 'private provider text', null],
    ['whatsapp_list_group_members', 'provider_forbidden', 'invite_permission', null]
  ];
  let refusal;
  const s = await setup(t, () => Response.json(refusal, {status: 403}));
  const grant = await s.grant(await s.register(), alice, [s.pick('a1', ...apps.whatsapp.capabilities.map(cap => cap.id))]);
  for (const [name, code, reason, message] of cases) {
    refusal = {code, provider_reason: reason, message: 'private provider text'};
    const result = (await (await s.rpc(grant.access_token, 'tools/call', {name, arguments:{connection_id:'a1',target_id:'fixture'}})).json()).result;
    assert.equal(result.isError,true);
    assert.doesNotMatch(result.content[0].text,/private provider text/);
    const detail = JSON.parse(result.content[0].text);
    assert.equal(detail.code,code);
    assert.equal(detail.provider_reason,message ? reason : undefined);
    if (message) assert.match(detail.message,message);
  }
});

test('partial WhatsApp reads guide the assistant using the actual watch and anchor state', async t => {
  const s = await setup(t, name => {
    if (name === 'whatsapp_list_message_items')
      return Response.json({conversation_id:'chat',items:[],coverage:'partial'});
    if (name === 'whatsapp_fetch_call_snapshot')
      return Response.json({items:[], coverage:'partial', snapshot_state:'requested', request_started_at:'2026-11-30T17:50:00Z', response_deadline:'2026-11-30T17:51:30Z', observation_ends_at:'2026-11-30T18:00:00Z'});
    if (name === 'whatsapp_read_history')
      return Response.json({messages:[],history_coverage:'partial',sync_state:'pending',request_scope:'account',anchor_status:'unavailable'});
  });
  const grant = await s.grant(await s.register(), alice, [
    s.pick('a1', ...apps.whatsapp.capabilities.map(cap => cap.id)),
    s.pick('a2','messaging.read','whatsapp.message_items_read')
  ]);
  const call = async (name,args) => (await (await s.rpc(grant.access_token,'tools/call',{
    name, arguments:{connection_id:'a1',...args}
  })).json()).result.structuredContent;
  const note = (await call('whatsapp_list_message_items',{conversation_id:'chat'})).observation_note;
  assert.match(note, /whatsapp_request_history_items/);
  assert.match(note, /Text search does not search poll objects/);
  const recentOnly = await call('whatsapp_list_message_items',{connection_id:'a2',conversation_id:'chat'});
  assert.doesNotMatch(recentOnly.observation_note, /whatsapp_request_history_items/);
  const feed = await call('whatsapp_fetch_call_snapshot',{});
  assert.match(feed.snapshot_note, /17:50:00Z.*17:51:30Z/);
  const history = await call('read_thread',{conversation_id:'chat',cursor:'phone:'});
  assert.match(history.history_note, /found none/);
});

test('rich references require current rich-item and message access on the selected account', async t => {
  const s = await setup(t, name => name === 'get_message_receipt' ? Response.json({code:'not_found'}, {status:404}) : undefined);
  const grant = await s.grant(await s.register(), alice, [
    s.pick('a1','whatsapp.receipts_read','whatsapp.message_items_read','messaging.read'),
    s.pick('a2','whatsapp.receipts_read','messaging.read')
  ]);
  const check = async (id, expected) => {
    await s.rpc(grant.access_token, 'tools/call', {name:'get_message_receipt',arguments:{connection_id:id,conversation_id:'chat',message_id:'poll'}});
    assert.equal(s.calls.at(-1).richRead, expected);
  };
  await check('a1','1');
  await check('a2',null);
  await s.db.prepare('UPDATE hub_connections SET permissions=? WHERE connection_id=?').bind(JSON.stringify(['whatsapp.receipts_read','whatsapp.message_items_read']), 'a1').run();
  await check('a1',null);
});

test('a requested phone-poll test distinguishes receipt from ordinary watch eligibility', async t => {
  let state;
  let items = [];
  const s = await setup(t, (name, args) => {
    if (name !== 'whatsapp_list_message_items') return;
    if (args.start_poll_test) state = 'awaiting';
    return Response.json({conversation_id:'chat', items, coverage:'partial',
      outgoing_retention:'requires_timer_evidence',
      ...(state && {poll_test:{title:'MCPicnic test fixture',options:['First','Second'],
        expires_at:'2026-12-01T01:10:00Z',state}})
    });
  });
  const grant = await s.grant(await s.register(), alice, [
    s.pick('a1','messaging.read','whatsapp.message_items_read'), s.pick('a2','messaging.read')
  ]);
  const list = async (args={}) => (await (await s.rpc(grant.access_token,'tools/call',{
    name:'whatsapp_list_message_items',arguments:{connection_id:'a1',conversation_id:'chat',...args}
  })).json()).result;
  const ordinary = (await list()).structuredContent;
  assert.equal(ordinary.poll_test, undefined);
  assert.match(ordinary.observation_note, /cannot establish whether the linked device received/);
  const started = (await list({start_poll_test:true})).structuredContent;
  assert.equal(started.poll_test.state,'awaiting');
  assert.equal(s.calls.at(-1).args.start_poll_test, true);
  state = 'excluded_unknown_timer';
  assert.match((await list()).structuredContent.observation_note, /received the matching test poll.*excluded/);
  assert.match((await list()).structuredContent.observation_note, /cannot restore/);
  items = [{kind:'poll', outgoing:true, text:'MCPicnic test fixture', options:['First','Second'], message_id:'recovered', timestamp:'2026-12-01T01:06:00Z'}];
  assert.match((await list()).structuredContent.observation_note, /matching outgoing poll is now/);
  state = 'captured';
  assert.match((await list()).structuredContent.observation_note, /added it to this chat/);
  const before = s.calls.length;
  assert.equal((await list({connection_id:'a2',start_poll_test:true})).isError, true);
  assert.equal(s.calls.length,before);
});

test('a member can edit one shared account while its assistant remains connected', async t => {
  const s = await setup(t);
  const client = await s.register();
  const issued = await s.grant(client, alice, [s.pick('a1', 'messaging.read'), s.pick('a2', 'messaging.read')]);
  const other = await s.grant(client, alice, [s.pick('a1', 'messaging.read')]);
  const grants = (await (await s.call('/api/grants', {}, alice)).json()).grants;
  const grantId = grants.find(grant => grant.connections.length === 2).id;
  const url = '/api/grants/' + grantId + '/permissions?app_id=whatsapp&connection_id=a1';
  const edit = (before, after, member = alice, headers = jsonHeaders) => s.call(url, {
    method: 'PATCH', headers, body: JSON.stringify({ previous_permissions: before, permissions: after })
  }, member);
  const list = async (token, name) => (await (await s.rpc(token, 'tools/list')).json()).result.tools.some(t => t.name === name);
  const inboxIds = async token => (await (await s.rpc(token, 'tools/call', { name: 'list_inboxes', arguments: {} })).json())
    .result.structuredContent.inboxes.map(inbox => inbox.connection_id).sort();
  const read = ['messaging.read'], send = ['messaging.send'];
  const options = await (await s.call(url, {}, alice)).json();
  assert.deepEqual(options.permissions, read);
  assert.ok(options.capabilities.some(c => c.id === send[0]));
  assert.ok(options.read_only_permissions.includes(read[0]));
  assert.equal((await s.call(url, {}, bob)).status, 404);
  assert.equal((await s.call(url.replace('connection_id=a1', 'connection_id=b1'), {}, alice)).status, 404);
  assert.equal((await edit(read, send, bob)).status, 404);
  assert.equal((await edit(read, send, alice, { ...jsonHeaders, Origin: 'https://elsewhere.example' })).status, 403);
  assert.equal((await edit(read, ['unavailable'])).status, 400);
  assert.equal((await edit(read, [send[0], send[0]])).status, 400);
  const dependent = options.capabilities.find(cap => cap.requires?.length);
  assert.ok(dependent);
  assert.equal((await edit(read, [dependent.id])).status, 400);
  assert.equal(await list(issued.access_token, 'send_message'), false);
  assert.equal((await edit(read, send)).status, 204);
  assert.equal(await list(issued.access_token, 'send_message'), true);
  assert.equal(await list(other.access_token, 'send_message'), false);
  assert.equal((await edit(read, [])).status, 409);
  assert.equal((await edit(send, [])).status, 204);
  assert.deepEqual(await inboxIds(issued.access_token), ['a2']);
  const attempt = await s.rpc(issued.access_token, 'tools/call', { name: 'send_message', arguments: { connection_id: 'a1', conversation_id: 'opaque-self', text: 'fixture', idempotency_key: 'edited-grant-call' } });
  assert.equal((await attempt.json()).result.isError, true);
  assert.equal(s.calls.length, 0);
  assert.equal(await list(issued.access_token, 'send_message'), false);
  assert.equal((await edit([], read)).status, 204);
  assert.deepEqual(await inboxIds(issued.access_token), ['a1', 'a2']);
  await s.call('/api/grants/' + grantId, { method: 'DELETE', headers: jsonHeaders }, alice);
  assert.equal((await edit(read, send)).status, 404);
});

test('downloads return image and audio parts directly and other files as an attachment resource', async t => {
  let media;
  const s = await setup(t, name => ['whatsapp_download_media', 'whatsapp_download_status_media'].includes(name) && Response.json(media));
  const grant = await s.grant(await s.register(), alice, [s.pick('a1', ...apps.whatsapp.capabilities.map(cap => cap.id))]);
  const call = async (name, args) => (await (await s.rpc(grant.access_token, 'tools/call', {name, arguments: {connection_id: 'a1', ...args}})).json()).result;
  for (const [mime, part] of [
    ['image/jpeg', {type: 'image', mimeType: 'image/jpeg', data: 'AQID'}],
    ['audio/ogg', {type: 'audio', mimeType: 'audio/ogg', data: 'AQID'}],
    ['application/pdf', {type: 'resource', resource: {uri: 'mcpicnic:attachment/m%2F1', mimeType: 'application/pdf', blob: 'AQID'}}]
  ]) {
    media = {data_base64: 'AQID', mime_type: mime, size: 3, filename: 'fixture'};
    const result = await call('whatsapp_download_media', {conversation_id: 'chat', message_id: 'm/1'});
    // The bytes travel once, in the file part; the structured result only describes the file.
    const file = {mime_type: mime, size: 3, filename: 'fixture'};
    assert.deepEqual(result.content, [part, {type: 'text', text: JSON.stringify(file)}]);
    assert.deepEqual(result.structuredContent, file);
    assert(matches(result.structuredContent, apps.whatsapp.operations.whatsapp_download_media.tool.outputSchema));
  }
  assert(!JSON.stringify(apps.whatsapp.operations.whatsapp_download_media.tool.outputSchema).includes('data_base64'));
  media = {data_base64: 'AQID', mime_type: 'video/mp4', size: 3, filename: 'status'};
  const status = await call('whatsapp_download_status_media', {item_id: 'item 1'});
  assert.deepEqual(status.content, [{type: 'resource', resource: {uri: 'mcpicnic:attachment/item%201', mimeType: 'video/mp4', blob: 'AQID'}}, {type: 'text', text: JSON.stringify({mime_type: 'video/mp4', size: 3, filename: 'status'})}]);
  assert.equal(status.structuredContent.data_base64, undefined);
  // An adapter reply without the bytes is withheld, not published as an empty file.
  media = {mime_type: 'image/png', size: 3, filename: 'fixture'};
  const missing = await call('whatsapp_download_media', {conversation_id: 'chat', message_id: 'm/1'});
  assert.equal(JSON.parse(missing.content[0].text).reason, 'invalid_adapter_response');
});

test('a bounded group refusal suggests the member role check only when that account can use it', async t => {
  const s = await setup(t, () => Response.json({code: 'provider_forbidden', provider_reason: 'forbidden'}, {status: 403}));
  const client = await s.register();
  const refusal = async (grant) => JSON.parse((await (await s.rpc(grant.access_token, 'tools/call', {
    name: 'whatsapp_list_community_members', arguments: {connection_id: 'a1', target_id: 'fixture'}
  })).json()).result.content[0].text);
  const withMembers = await refusal(await s.grant(client, alice, [s.pick('a1', 'whatsapp.community_members_read', 'whatsapp.members_read')]));
  assert.match(withMembers.message, /^WhatsApp returned 403 for this group query\. .* linked_account_role with whatsapp_list_group_members on this same target\.$/);
  const without = await refusal(await s.grant(client, alice, [s.pick('a1', 'whatsapp.community_members_read')]));
  assert.equal(without.message, 'WhatsApp returned 403 for this group query. The response does not identify your role.');
});

test('WhatsApp calls tell the adapter which directory permissions the grant still holds', async t => {
  const s = await setup(t);
  const client = await s.register();
  const call = async (grant, target) => (await (await s.rpc(grant.access_token, 'tools/call', {
    name: 'whatsapp_list_community_members', arguments: {connection_id: 'a1', target_id: target}
  })).json()).result;
  const plain = await s.grant(client, alice, [s.pick('a1', 'whatsapp.community_members_read')]);
  await call(plain, 'fixture');
  assert.equal(s.calls.at(-1).targetCapabilities, 'whatsapp.community_members_read');
  const directories = await s.grant(client, alice, [s.pick('a1', 'whatsapp.community_members_read', 'whatsapp.communities_read', 'whatsapp.contacts_read')]);
  await call(directories, 'wdm.handle');
  assert.equal(s.calls.at(-1).targetCapabilities, 'whatsapp.contacts_read whatsapp.communities_read whatsapp.community_members_read');
  const before = s.calls.length;
  assert.equal((await call(plain, 'wdm.handle')).isError, true);
  assert.equal(s.calls.length, before);
  // Member IDs need one of the member-list permissions; the adapter checks which.
  const manage = async (grant) => (await (await s.rpc(grant.access_token, 'tools/call', {
    name: 'whatsapp_manage_group', arguments: {connection_id: 'a1', target_id: 'fixture', member_id: 'wam.person', action: 'remove', idempotency_key: 'k'}
  })).json()).result;
  const noLists = await s.grant(client, alice, [s.pick('a1', 'whatsapp.groups_manage')]);
  assert.equal((await manage(noLists)).isError, true);
  assert.equal(s.calls.length, before);
  const withBlocks = await s.grant(client, alice, [s.pick('a1', 'whatsapp.groups_manage', 'whatsapp.blocks_read')]);
  await manage(withBlocks);
  assert.equal(s.calls.length, before + 1);
  assert.equal(s.calls.at(-1).targetCapabilities, 'whatsapp.blocks_read');
});

test('a bound rate limiter guards only anonymous OAuth endpoints, keyed by path and client IP', async t => {
  const s = await setup(t);
  const keys = [];
  let allow = true;
  s.env.HUB_RATE_LIMIT = { limit: async ({key}) => { keys.push(key); return {success: allow}; } };
  const client = await s.register();
  const grant = await s.grant(client, alice, [s.pick('a1', 'messaging.read')]);
  assert.deepEqual([...new Set(keys)].sort(), ['/oauth/authorize/unknown', '/oauth/register/unknown', '/oauth/token/unknown']);
  allow = false;
  const blocked = await s.post('/oauth/register', {redirect_uris: [client.redirect_uris[0]]}, {'CF-Connecting-IP': '198.51.100.7'});
  assert.equal(blocked.status, 429);
  assert.equal(blocked.headers.get('retry-after'), '60');
  assert.equal(keys.at(-1), '/oauth/register/198.51.100.7');
  const before = keys.length;
  const listed = await s.rpc(grant.access_token, 'tools/list');
  assert.equal(listed.status, 200);
  assert.equal(keys.length, before);
});

test('read failures carry a known content-free reason and drop unknown ones', async t => {
  let reply;
  const s = await setup(t, () => reply());
  const grant = await s.grant(await s.register(), alice, [s.pick('a1', ...apps.whatsapp.capabilities.map(cap => cap.id))]);
  const call = async (name, args) => {
    const result = (await (await s.rpc(grant.access_token, 'tools/call', {name, arguments: {connection_id: 'a1', ...args}})).json()).result;
    assert.equal(result.isError, true);
    return JSON.parse(result.content[0].text);
  };
  const media = {conversation_id: 'chat', message_id: 'm1'};
  reply = () => Response.json({code: 'temporarily_unavailable', reason: 'media_download_failed', message: 'x'}, {status: 503});
  let detail = await call('whatsapp_download_media', media);
  assert.equal(detail.reason, 'media_download_failed');
  assert.match(detail.message, /^The account is temporarily unavailable\. Downloading the attachment/);
  reply = () => Response.json({code: 'not_found', reason: 'media_expired', message: 'x'}, {status: 404});
  assert.equal((await call('whatsapp_download_media', media)).reason, 'media_expired');
  // A reason that does not belong to the code, or is unknown, is dropped.
  reply = () => Response.json({code: 'not_found', reason: 'account_offline', message: 'x'}, {status: 404});
  detail = await call('whatsapp_download_media', media);
  assert.deepEqual(detail, {code: 'not_found', message: 'The requested item is unavailable. If the message is older than the current item watch, use whatsapp_request_history_items for this chat, then list its items again.'});
  reply = () => Response.json({code: 'temporarily_unavailable', reason: 'private text', message: 'x'}, {status: 503});
  assert.equal((await call('whatsapp_download_media', media)).reason, undefined);
  // The hub's own failures.
  reply = () => Response.json({unexpected: true});
  assert.equal((await call('whatsapp_download_media', media)).reason, 'invalid_adapter_response');
  reply = () => { throw new TypeError('network'); };
  assert.equal((await call('whatsapp_download_media', media)).reason, 'adapter_unreachable');
  reply = () => { throw new DOMException('timed out', 'TimeoutError'); };
  assert.equal((await call('whatsapp_download_media', media)).reason, 'adapter_timeout');
  reply = () => new Response('not json', {headers: {'content-type': 'application/json'}});
  assert.equal((await call('whatsapp_download_media', media)).reason, 'invalid_adapter_response');
});

test('write failures never carry a reason', async t => {
  const s = await setup(t, () => Response.json({code: 'temporarily_unavailable', reason: 'account_offline', message: 'x'}, {status: 503}));
  const grant = await s.grant(await s.register(), alice, [s.pick('a1', ...apps.whatsapp.capabilities.map(cap => cap.id))]);
  const result = (await (await s.rpc(grant.access_token, 'tools/call', {name: 'send_message', arguments: {connection_id: 'a1', conversation_id: 'chat', text: 'hi', idempotency_key: 'k-0123456789abcdef'}})).json()).result;
  assert.deepEqual(JSON.parse(result.content[0].text), {code: 'temporarily_unavailable', message: 'The account is temporarily unavailable.'});
});

test('a poll tool on another kind of message explains the mismatch', async t => {
  const s = await setup(t, () => Response.json({code: 'wrong_item_kind', message: 'x'}, {status: 422}));
  const grant = await s.grant(await s.register(), alice, [s.pick('a1', ...apps.whatsapp.capabilities.map(cap => cap.id))]);
  const result = (await (await s.rpc(grant.access_token, 'tools/call', {name: 'whatsapp_poll_results', arguments: {connection_id: 'a1', conversation_id: 'chat', message_id: 'm1'}})).json()).result;
  const detail = JSON.parse(result.content[0].text);
  assert.equal(detail.code, 'wrong_item_kind');
  assert.match(detail.message, /not a poll.* Use whatsapp_list_message_items on this account/);
  const narrow = await s.grant(await s.register(), alice, [s.pick('a1', 'messaging.read', 'whatsapp.poll_read')]);
  const bare = JSON.parse((await (await s.rpc(narrow.access_token, 'tools/call', {name: 'whatsapp_poll_results', arguments: {connection_id: 'a1', conversation_id: 'chat', message_id: 'm1'}})).json()).result.content[0].text);
  assert.doesNotMatch(bare.message, /whatsapp_list_message_items/);
});

test('the adapter cannot claim a hub-only reason, and a proxy error page reads as unreachable', async t => {
  let reply;
  const s = await setup(t, () => reply());
  const grant = await s.grant(await s.register(), alice, [s.pick('a1', ...apps.whatsapp.capabilities.map(cap => cap.id))]);
  const call = async () => JSON.parse((await (await s.rpc(grant.access_token, 'tools/call', {name: 'whatsapp_download_media', arguments: {connection_id: 'a1', conversation_id: 'chat', message_id: 'm1'}})).json()).result.content[0].text);
  reply = () => Response.json({code: 'temporarily_unavailable', reason: 'adapter_timeout', message: 'x'}, {status: 503});
  assert.equal((await call()).reason, undefined);
  reply = () => new Response('<html>Bad gateway</html>', {status: 502, headers: {'content-type': 'text/html'}});
  assert.equal((await call()).reason, 'adapter_unreachable');
});

test('an unrecognized adapter code cannot borrow a diagnosis', async t => {
  const s = await setup(t, () => Response.json({code: 'mystery', reason: 'account_offline', message: 'x'}, {status: 503}));
  const grant = await s.grant(await s.register(), alice, [s.pick('a1', ...apps.whatsapp.capabilities.map(cap => cap.id))]);
  const result = (await (await s.rpc(grant.access_token, 'tools/call', {name: 'whatsapp_download_media', arguments: {connection_id: 'a1', conversation_id: 'chat', message_id: 'm1'}})).json()).result;
  assert.deepEqual(JSON.parse(result.content[0].text), {code: 'temporarily_unavailable', message: 'The account is temporarily unavailable.'});
});

test('a chat list with group names is withheld when the group permission is revoked in flight', async t => {
  let revoke = false;
  const s = await setup(t, async () => {
    if (revoke) await s.db.prepare('UPDATE hub_connections SET permissions=? WHERE connection_id=?')
      .bind(JSON.stringify(['messaging.read']), 'a1').run();
    return Response.json({threads: [{conversation_id: 'group', label: 'Team'}], history_coverage: 'partial'});
  });
  const grant = await s.grant(await s.register(), alice, [s.pick('a1', 'messaging.read', 'whatsapp.groups_read')]);
  const list = async () => (await (await s.rpc(grant.access_token, 'tools/call', {name: 'list_threads', arguments: {connection_id: 'a1'}})).json()).result;
  assert.equal((await list()).structuredContent.threads[0].label, 'Team');
  assert.equal(s.calls.at(-1).targetCapabilities, 'whatsapp.groups_read');
  revoke = true;
  assert.equal(JSON.parse((await list()).content[0].text).code, 'access_denied');
  // Without the group permission no names are requested, and the list is released.
  revoke = false;
  const plain = await s.grant(await s.register(), alice, [s.pick('a1', 'messaging.read')]);
  const result = (await (await s.rpc(plain.access_token, 'tools/call', {name: 'list_threads', arguments: {connection_id: 'a1'}})).json()).result;
  assert.equal(result.isError, undefined);
});

test('a read result is withheld when its own permission is revoked in flight', async t => {
  let revoke = false;
  const s = await setup(t, async () => {
    if (revoke) await s.db.prepare('UPDATE hub_connections SET permissions=? WHERE connection_id=?')
      .bind(JSON.stringify(['whatsapp.groups_read']), 'a1').run();
    return Response.json({threads: [{conversation_id: 'direct', label: 'Ada'}], history_coverage: 'partial'});
  });
  const grant = await s.grant(await s.register(), alice, [s.pick('a1', 'messaging.read', 'whatsapp.groups_read')]);
  const list = async () => (await (await s.rpc(grant.access_token, 'tools/call', {name: 'list_threads', arguments: {connection_id: 'a1'}})).json()).result;
  assert.equal((await list()).structuredContent.threads[0].label, 'Ada');
  revoke = true;
  assert.equal(JSON.parse((await list()).content[0].text).code, 'access_denied');
});

test('a missing rich item points to the history request only when it can help', async t => {
  let reply;
  const s = await setup(t, () => reply());
  const full = await s.grant(await s.register(), alice, [s.pick('a1', ...apps.whatsapp.capabilities.map(cap => cap.id))]);
  const narrow = await s.grant(await s.register(), alice, [s.pick('a1', 'messaging.read', 'whatsapp.message_items_read', 'whatsapp.media_read')]);
  const call = async (grant, name) => JSON.parse((await (await s.rpc(grant.access_token, 'tools/call', {name, arguments: {connection_id: 'a1', conversation_id: 'chat', message_id: 'm1'}})).json()).result.content[0].text);
  reply = () => Response.json({code: 'not_found', message: 'x'}, {status: 404});
  assert.match((await call(full, 'whatsapp_download_media')).message, /use whatsapp_request_history_items for this chat/);
  assert.match((await call(full, 'whatsapp_poll_results')).message, /use whatsapp_request_history_items for this chat/);
  assert.equal((await call(narrow, 'whatsapp_download_media')).message, 'The requested item is unavailable.');
  // An expired file is not fixed by requesting history.
  reply = () => Response.json({code: 'not_found', reason: 'media_expired', message: 'x'}, {status: 404});
  assert.doesNotMatch((await call(full, 'whatsapp_download_media')).message, /whatsapp_request_history_items/);
});

test('an unobserved details target gets a hub note, and the adapter cannot supply one', async t => {
  let observed;
  const s = await setup(t, () => Response.json({history_coverage: 'partial', sync_state: 'received', target_observed: observed, chats: [], messages: [], observation_note: 'from adapter'}));
  const permissions = [...new Set([...apps.whatsapp.operations.whatsapp_history_details.required, 'messaging.read'])];
  const grant = await s.grant(await s.register(), alice, [s.pick('a1', ...permissions)]);
  const call = async args => (await (await s.rpc(grant.access_token, 'tools/call', {name: 'whatsapp_history_details', arguments: {connection_id: 'a1', conversation_id: 'chat', ...args}})).json()).result.structuredContent;
  observed = false;
  assert.match((await call({message_id: 'm1'})).observation_note, /^No matching message appeared/);
  assert.match((await call({})).observation_note, /^No metadata for this chat/);
  observed = true;
  assert.equal((await call({message_id: 'm1'})).observation_note, undefined);
});

test('a details reply under the chat’s other address explains the different IDs', async t => {
  const s = await setup(t, () => Response.json({history_coverage: 'partial', sync_state: 'received', target_observed: true, chats: [{conversation_id: 'other', label: 'Ada'}], messages: []}));
  const permissions = [...new Set([...apps.whatsapp.operations.whatsapp_history_details.required, 'messaging.read', 'whatsapp.contacts_read'])];
  const grant = await s.grant(await s.register(), alice, [s.pick('a1', ...permissions)]);
  const call = async conversation_id => (await (await s.rpc(grant.access_token, 'tools/call', {name: 'whatsapp_history_details', arguments: {connection_id: 'a1', conversation_id}})).json()).result.structuredContent;
  assert.match((await call('chat')).observation_note, /reported this chat under its other address/);
  assert.equal((await call('other')).observation_note, undefined);
  // A directory ID is always answered with chat IDs; that is not another address.
  assert.equal((await call('wdc.sealed')).observation_note, undefined);
});

test('account-wide details explain what the list covers', async t => {
  let state = 'pending';
  const s = await setup(t, () => Response.json({history_coverage: 'partial', sync_state: state, chats: [], messages: []}));
  const grant = await s.grant(await s.register(), alice, [s.pick('a1', ...apps.whatsapp.operations.whatsapp_history_details.required)]);
  const call = async () => (await (await s.rpc(grant.access_token, 'tools/call', {name: 'whatsapp_history_details', arguments: {connection_id: 'a1'}})).json()).result.structuredContent;
  assert.match((await call()).observation_note, /has not answered .* Ask again/);
  state = 'timed_out';
  assert.match((await call()).observation_note, /did not answer .* specific conversation_id/);
  state = 'received';
  assert.match((await call()).observation_note, /not every chat on the account/);
});

test('saved contact names are withheld when the contacts permission is revoked in flight', async t => {
  let revoke = false;
  const required = apps.whatsapp.operations.whatsapp_read_history.required;
  const s = await setup(t, async () => {
    if (revoke) await s.db.prepare('UPDATE hub_connections SET permissions=? WHERE connection_id=?')
      .bind(JSON.stringify(required), 'a1').run();
    return Response.json({history_coverage: 'partial', sync_state: 'received', messages: [{message_id: 'm', conversation_id: 'c', sender: 'Ada', timestamp: '2026-01-01T00:00:00Z', text: 'hi'}]});
  });
  const grant = await s.grant(await s.register(), alice, [s.pick('a1', ...required, 'whatsapp.contacts_read')]);
  const read = async () => (await (await s.rpc(grant.access_token, 'tools/call', {name: 'whatsapp_read_history', arguments: {connection_id: 'a1', conversation_id: 'c'}})).json()).result;
  assert.equal((await read()).structuredContent.messages[0].sender, 'Ada');
  assert.match(s.calls.at(-1).targetCapabilities, /whatsapp\.contacts_read/);
  revoke = true;
  assert.equal(JSON.parse((await read()).content[0].text).code, 'access_denied');
});

test('a bad cursor says so, and history tools treat "phone:" as the start', async t => {
  const s = await setup(t, (name, args) => args?.cursor
    ? Response.json({code: 'invalid_input', reason: 'invalid_cursor', message: 'x'}, {status: 400})
    : Response.json({history_coverage: 'partial', sync_state: 'received', threads: [{conversation_id: 'c', label: 'Ada'}]}));
  const grant = await s.grant(await s.register(), alice, [s.pick('a1', ...apps.whatsapp.operations.whatsapp_list_history_chats.required)]);
  const call = async cursor => (await (await s.rpc(grant.access_token, 'tools/call', {name: 'whatsapp_list_history_chats', arguments: {connection_id: 'a1', cursor}})).json()).result;
  const bad = JSON.parse((await call('garbage')).content[0].text);
  assert.equal(bad.reason, 'invalid_cursor');
  assert.match(bad.message, /cursor is not valid here/);
  const start = await call('phone:');
  assert.equal(start.isError, undefined);
  assert.equal(s.calls.at(-1).args.cursor, undefined);
});

test('history details also treat "phone:" as the start', async t => {
  const s = await setup(t, () => Response.json({history_coverage: 'partial', sync_state: 'received', chats: [], messages: []}));
  const grant = await s.grant(await s.register(), alice, [s.pick('a1', ...apps.whatsapp.operations.whatsapp_history_details.required)]);
  const result = (await (await s.rpc(grant.access_token, 'tools/call', {name: 'whatsapp_history_details', arguments: {connection_id: 'a1', cursor: 'phone:'}})).json()).result;
  assert.equal(result.isError, undefined);
  assert.equal(s.calls.at(-1).args.cursor, undefined);
});

test('an indexed read is not withheld for contacts access it never used', async t => {
  let revoke = false;
  const s = await setup(t, async name => {
    if (revoke) await s.db.prepare('UPDATE hub_connections SET permissions=? WHERE connection_id=?')
      .bind(JSON.stringify(['messaging.read']), 'a1').run();
    if (name === 'read_thread') return Response.json({messages: [{message_id: 'm', conversation_id: 'c', sender: 'Ada', timestamp: '2026-01-01T00:00:00Z', text: 'hi'}], history_coverage: 'partial'});
  });
  const grant = await s.grant(await s.register(), alice, [s.pick('a1', 'messaging.read', 'whatsapp.contacts_read')]);
  revoke = true;
  const result = (await (await s.rpc(grant.access_token, 'tools/call', {name: 'read_thread', arguments: {connection_id: 'a1', conversation_id: 'c'}})).json()).result;
  assert.equal(result.isError, undefined);
  assert.equal(result.structuredContent.messages[0].sender, 'Ada');
});
