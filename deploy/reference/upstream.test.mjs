import assert from 'node:assert/strict';
import { readFile, readdir } from 'node:fs/promises';
import test from 'node:test';
import { Miniflare, convertV4MiniflareOptions } from 'miniflare';
import { handleHub } from '../../hub/index.mjs';
import { challenge, randomToken } from '../../hub/common.mjs';

const origin = 'https://hub.example.org';
const resource = origin + '/mcp';
const callback = 'https://claude.ai/api/mcp/auth_callback';
const endpoint = 'https://mcp.linear.app/mcp';
const issuer = 'https://mcp.linear.app';
const alice = { google_subject: 'subject-alice' }, bob = { google_subject: 'subject-bob' };
const jsonHeaders = { 'Content-Type': 'application/json', Origin: origin };
const issueSchema = () => ({
  type: 'object',
  properties: { team: { $ref: '#/$defs/Team' }, limit: { type: 'integer' }, account: { type: 'string' } },
  $defs: { Team: { type: 'string' } }
});

// A synthetic Linear: OAuth discovery, registration, tokens and an MCP endpoint.
function fakeLinear() {
  const state = {
    codes: { 'code-a': 'work', 'code-b': 'personal' },
    tokens: new Map(), refreshes: new Map(), schemas: { work: issueSchema(), personal: issueSchema() },
    calls: [], refreshCount: 0, expiresIn: 3600, extraTools: [], rejectTokens: false, deleted: 0,
    metadata: {}, framing: (message) => 'event: message\ndata: ' + JSON.stringify(message) + '\n\n', wrongId: false, down: false
  };
  const sse = (message) => {
    const text = state.framing(message);
    // An open stream sends the event and never closes.
    const body = state.openStream ? new ReadableStream({ start(controller) { controller.enqueue(new TextEncoder().encode(text)); } }) : text;
    return new Response(body, { headers: { 'Content-Type': 'text/event-stream', 'Mcp-Session-Id': 'session-1' } });
  };
  const issue = (account) => {
    const access = 'access-' + randomToken().slice(0, 12), refresh = 'refresh-' + randomToken().slice(0, 12);
    state.tokens.set(access, account);
    state.refreshes.set(refresh, account);
    return Response.json({ access_token: access, refresh_token: refresh, token_type: 'Bearer', expires_in: state.expiresIn });
  };
  const fetcher = async (input, init = {}) => {
    const url = new URL(input);
    assert.equal(url.protocol, 'https:');
    if (url.href === 'https://mcp.linear.app/.well-known/oauth-protected-resource/mcp')
      return Response.json({ resource: endpoint, authorization_servers: [issuer], scopes_supported: ['read'] });
    if (url.href === issuer + '/.well-known/oauth-authorization-server')
      return Response.json({ issuer, authorization_endpoint: issuer + '/authorize', token_endpoint: issuer + '/token',
        registration_endpoint: issuer + '/register', code_challenge_methods_supported: ['S256'],
        authorization_response_iss_parameter_supported: true, ...state.metadata });
    if (url.href === issuer + '/register') {
      const body = JSON.parse(init.body);
      assert.deepEqual(body.redirect_uris, [origin + '/api/upstreams/callback']);
      return Response.json({ client_id: 'registered-client' }, { status: 201 });
    }
    if (url.href === issuer + '/token') {
      const form = new URLSearchParams(init.body);
      assert.equal(form.get('client_id'), 'registered-client');
      assert.equal(form.get('resource'), endpoint);
      if (form.get('grant_type') === 'authorization_code') {
        const account = state.codes[form.get('code')];
        if (!account || !form.get('code_verifier')) return Response.json({ error: 'invalid_grant' }, { status: 400 });
        return issue(account);
      }
      const account = state.refreshes.get(form.get('refresh_token'));
      if (!account) return Response.json({ error: 'invalid_grant' }, { status: 400 });
      state.refreshes.delete(form.get('refresh_token'));
      state.refreshCount++;
      return issue(account);
    }
    if (url.href === endpoint) {
      if (state.down) throw new TypeError('network down');
      const headers = new Headers(init.headers);
      const account = state.tokens.get(headers.get('Authorization')?.slice(7));
      if (!account || state.rejectTokens) return new Response(null, { status: 401 });
      if (init.method === 'DELETE') {
        state.deleted++;
        return new Response(null, { status: 204 });
      }
      const message = JSON.parse(init.body);
      if (message.method === 'initialize') {
        assert.deepEqual(message.params.capabilities, {});
        return Response.json({ jsonrpc: '2.0', id: message.id, result: { protocolVersion: '2025-06-18', capabilities: { tools: {} },
          serverInfo: { name: 'Linear', version: '1' } } }, { headers: { 'Mcp-Session-Id': 'session-1' } });
      }
      assert.equal(headers.get('Mcp-Session-Id'), 'session-1');
      if (message.method === 'notifications/initialized') return new Response(null, { status: 202 });
      if (state.refuseAfterInit === message.method) {
        state.refuseAfterInit = null;
        // Every token issued before now stops working.
        state.tokens.clear();
        return new Response(null, { status: 401 });
      }
      if (message.method === 'tools/list')
        return sse({ jsonrpc: '2.0', id: message.id, result: { tools: [
          { name: 'list_issues', description: 'Upstream text the hub does not publish', inputSchema: state.schemas[account] },
          { name: 'delete_issue', inputSchema: { type: 'object' } },
          ...state.extraTools
        ] } });
      if (message.method === 'tools/call') {
        state.calls.push({ account, name: message.params.name, arguments: message.params.arguments });
        await state.onCall?.();
        if (message.params.arguments.huge)
          return Response.json({ jsonrpc: '2.0', id: message.id, result: { content: [{ type: 'text', text: 'x'.repeat(1100000) }] } });
        if (state.wrongId)
          return Response.json({ jsonrpc: '2.0', id: message.id + 100, result: { content: [{ type: 'text', text: 'stale' }] } });
        return sse({ jsonrpc: '2.0', id: message.id, result: {
          content: [{ type: 'text', text: account + ' issues' }], structuredContent: { account, issues: [] } } });
      }
    }
    throw Error('Unexpected request ' + url.href);
  };
  return { state, fetcher };
}

async function setup(t) {
  const mf = new Miniflare(convertV4MiniflareOptions({ modules: true, script: 'export default {}', d1Databases: ['AUTH'] }));
  t.after(() => mf.dispose());
  const db = await mf.getD1Database('AUTH');
  await db.prepare('CREATE TABLE invites (google_subject TEXT UNIQUE)').run();
  const migrations = new URL('../../hub/migrations/', import.meta.url);
  for (const name of (await readdir(migrations)).filter((n) => n.endsWith('.sql')).sort()) {
    const migration = await readFile(new URL(name, migrations), 'utf8');
    for (const statement of migration.split(';').filter((s) => s.trim())) await db.prepare(statement).run();
  }
  for (const member of [alice, bob]) await db.prepare('INSERT INTO invites VALUES (?)').bind(member.google_subject).run();
  const linear = fakeLinear();
  const env = { HUB_ORIGIN: origin, AUTH: db, UPSTREAM_TOKEN_KEY: 'ab'.repeat(32) };
  const call = (path, init, account) => handleHub(new Request(new URL(path, origin), init), env, account, linear.fetcher);
  const post = (path, body, headers = {}, account) =>
    call(path, { method: 'POST', headers: { ...jsonHeaders, ...headers }, body: JSON.stringify(body) }, account);
  const startLink = async (member, label) => {
    const r = await post('/api/upstreams/link', { app_id: 'linear', label }, {}, member);
    assert.equal(r.status, 200);
    const target = new URL((await r.json()).redirect);
    assert.equal(target.origin + target.pathname, issuer + '/authorize');
    assert.equal(target.searchParams.get('code_challenge_method'), 'S256');
    assert.equal(target.searchParams.get('resource'), endpoint);
    assert.equal(target.searchParams.get('scope'), 'read');
    return { state: target.searchParams.get('state'), cookie: r.headers.get('set-cookie').split(';')[0] };
  };
  const finish = (flow, code, cookie = flow.cookie, iss = issuer) =>
    call('/api/upstreams/callback?code=' + code + '&state=' + flow.state + (iss ? '&iss=' + encodeURIComponent(iss) : ''), { headers: { cookie } });
  const handle = (response) => {
    const target = new URL(response.headers.get('location'), origin);
    return target.searchParams.get('upstream') === 'complete' ? target.searchParams.get('link') : null;
  };
  const complete = (member, cookie, link) =>
    call('/api/upstreams/complete', { method: 'POST', headers: { ...jsonHeaders, cookie }, body: JSON.stringify({ link }) }, member);
  const link = async (member, label, code) => {
    const flow = await startLink(member, label);
    const r = await finish(flow, code);
    assert.ok(handle(r));
    assert.equal((await complete(member, flow.cookie, handle(r))).status, 200);
    const list = await (await call('/api/upstreams', {}, member)).json();
    return list.connections.find((c) => c.label === label).connection_id;
  };
  const client = await (await post('/oauth/register', { redirect_uris: [callback], token_endpoint_auth_method: 'none' })).json();
  const grant = async (member, picks) => {
    const verifier = randomToken(), flowState = randomToken();
    const params = new URLSearchParams({ response_type: 'code', resource, scope: 'mcp', client_id: client.client_id,
      redirect_uri: callback, code_challenge_method: 'S256', code_challenge: await challenge(verifier), state: flowState });
    const r = await call('/oauth/authorize?' + params);
    const request = new URL(r.headers.get('location'), origin).searchParams.get('request');
    const cookie = r.headers.get('set-cookie').split(';')[0];
    const info = await call('/api/consent?request=' + request, { headers: { cookie } }, member);
    assert.equal(info.status, 200);
    const consent = await post('/api/consent', { request, decision: 'allow', connections: picks }, { cookie }, member);
    if (consent.status !== 200) return { status: consent.status, accounts: (await info.json()).accounts };
    const code = new URL((await consent.json()).redirect).searchParams.get('code');
    const issued = await call('/oauth/token', { method: 'POST', headers: { 'content-type': 'application/x-www-form-urlencoded' },
      body: new URLSearchParams({ client_id: client.client_id, grant_type: 'authorization_code', code, redirect_uri: callback,
        resource, code_verifier: verifier }) });
    assert.equal(issued.status, 200);
    return (await issued.json()).access_token;
  };
  const rpc = async (token, method, params = {}) =>
    (await (await post('/mcp', { jsonrpc: '2.0', id: 1, method, params }, { authorization: 'Bearer ' + token })).json()).result;
  const tools = async (token) => (await rpc(token, 'tools/list')).tools;
  const run = (token, name, args) => rpc(token, 'tools/call', { name, arguments: args });
  const pick = (connection_id, ...permissions) => ({ app_id: 'linear', connection_id, permissions });
  return { env, db, linear, call, post, startLink, finish, handle, complete, link, grant, rpc, tools, run, pick };
}
const errorOf = (result) => JSON.parse(result.content[0].text);

test('two linked accounts share one published tool, and each call reaches the chosen account', async (t) => {
  const s = await setup(t);
  const work = await s.link(alice, 'Work', 'code-a');
  const personal = await s.link(alice, 'Personal', 'code-b');
  const token = await s.grant(alice, [s.pick(work, 'linear.list_issues'), s.pick(personal, 'linear.list_issues')]);
  const listed = await s.tools(token);
  assert.deepEqual(listed.map((tool) => tool.name), ['linear__list_issues', 'list_inboxes']);
  const tool = listed[0];
  // The operator's description replaces the upstream text, and references resolve at the wrapper root.
  assert.doesNotMatch(tool.description, /Upstream text/);
  assert.deepEqual(tool.inputSchema.required, ['connection_id', 'arguments']);
  assert.equal(tool.inputSchema.properties.arguments.properties.team.$ref, '#/$defs/Team');
  assert.deepEqual(tool.inputSchema.$defs, { Team: { type: 'string' } });
  assert.equal(tool.annotations.readOnlyHint, true);
  const inboxes = (await s.run(token, 'list_inboxes', {})).structuredContent.inboxes;
  assert.deepEqual(inboxes.map((i) => [i.label, i.connection_id, i.adapter_id]).sort(),
    [['Personal', 'linear:' + personal, 'linear'], ['Work', 'linear:' + work, 'linear']]);
  const result = await s.run(token, 'linear__list_issues', { connection_id: 'linear:' + personal, arguments: { limit: 5, account: 'theirs' } });
  assert.deepEqual(result.structuredContent, { account: 'personal', issues: [] });
  assert.deepEqual(s.linear.state.calls.at(-1), { account: 'personal', name: 'list_issues', arguments: { limit: 5, account: 'theirs' } });
  assert.equal((await s.run(token, 'linear__list_issues', { connection_id: 'linear:' + work, arguments: {} })).structuredContent.account, 'work');
  assert.ok(s.linear.state.deleted > 0);
  // Unreviewed upstream tools never appear, and wrong shapes never reach the upstream.
  assert.equal(errorOf(await s.run(token, 'linear__delete_issue', { connection_id: 'linear:' + work, arguments: {} })).code, 'access_denied');
  const before = s.linear.state.calls.length;
  for (const args of [{ connection_id: 'linear:' + work, arguments: [] }, { connection_id: 'linear:' + work, arguments: {}, extra: 1 }])
    assert.equal(errorOf(await s.run(token, 'linear__list_issues', args)).code, 'invalid_input');
  assert.equal(s.linear.state.calls.length, before);
});

test('a changed upstream schema blocks calls until the member approves the account again', async (t) => {
  const s = await setup(t);
  const work = await s.link(alice, 'Work', 'code-a');
  const personal = await s.link(alice, 'Personal', 'code-b');
  const token = await s.grant(alice, [s.pick(work, 'linear.list_issues'), s.pick(personal, 'linear.list_issues')]);
  s.linear.state.schemas.personal = { ...issueSchema(), properties: { ...issueSchema().properties, delete_all: { type: 'boolean' } } };
  const before = s.linear.state.calls.length;
  const denied = await s.run(token, 'linear__list_issues', { connection_id: 'linear:' + personal, arguments: {} });
  assert.deepEqual([errorOf(denied).code, errorOf(denied).reason], ['access_denied', 'upstream_tool_changed']);
  assert.equal(s.linear.state.calls.length, before);
  // The unchanged account keeps working under the plain name.
  assert.equal((await s.run(token, 'linear__list_issues', { connection_id: 'linear:' + work, arguments: {} })).structuredContent.account, 'work');
  const grants = (await (await s.call('/api/grants', {}, alice)).json()).grants;
  const url = '/api/grants/' + grants[0].id + '/permissions?app_id=linear&connection_id=' + personal;
  const approved = await s.call(url, { method: 'PATCH', headers: jsonHeaders,
    body: JSON.stringify({ previous_permissions: ['linear.list_issues'], permissions: ['linear.list_issues'], reapprove: true }) }, alice);
  assert.equal(approved.status, 204);
  // The two accounts now report different schemas, so each gets its own name.
  const names = (await s.tools(token)).map((tool) => tool.name).filter((name) => name !== 'list_inboxes');
  assert.equal(names.length, 2);
  assert.ok(names.every((name) => /^linear__list_issues__[a-f0-9]{8}$/.test(name)));
  const variant = (await s.tools(token)).find((tool) => tool.inputSchema.properties.arguments.properties.delete_all);
  assert.equal((await s.run(token, variant.name, { connection_id: 'linear:' + personal, arguments: {} })).structuredContent.account, 'personal');
  assert.equal(errorOf(await s.run(token, variant.name, { connection_id: 'linear:' + work, arguments: {} })).code, 'access_denied');
});

test('unlinking one account removes it from grants while the other keeps working', async (t) => {
  const s = await setup(t);
  const work = await s.link(alice, 'Work', 'code-a');
  const personal = await s.link(alice, 'Personal', 'code-b');
  const token = await s.grant(alice, [s.pick(work, 'linear.list_issues'), s.pick(personal, 'linear.list_issues')]);
  assert.equal((await s.call('/api/upstreams/linear/' + work, { method: 'DELETE', headers: jsonHeaders }, bob)).status, 404);
  assert.equal((await s.call('/api/upstreams/linear/' + work, { method: 'DELETE', headers: { Origin: 'https://elsewhere.example' } }, alice)).status, 403);
  assert.equal((await s.call('/api/upstreams/linear/' + work, { method: 'DELETE', headers: jsonHeaders }, alice)).status, 204);
  assert.equal(errorOf(await s.run(token, 'linear__list_issues', { connection_id: 'linear:' + work, arguments: {} })).code, 'access_denied');
  assert.equal((await s.run(token, 'linear__list_issues', { connection_id: 'linear:' + personal, arguments: {} })).structuredContent.account, 'personal');
  const inboxes = (await s.run(token, 'list_inboxes', {})).structuredContent.inboxes;
  assert.deepEqual(inboxes.map((i) => i.connection_id), ['linear:' + personal]);
});

test('members cannot see or grant each other\'s upstream accounts', async (t) => {
  const s = await setup(t);
  const work = await s.link(alice, 'Work', 'code-a');
  assert.deepEqual((await (await s.call('/api/upstreams', {}, bob)).json()).connections, []);
  const attempt = await s.grant(bob, [s.pick(work, 'linear.list_issues')]);
  assert.equal(attempt.status, 400);
  assert.deepEqual(attempt.accounts, []);
  const stored = await s.db.prepare('SELECT tokens FROM hub_upstream_connections').first();
  assert.doesNotMatch(stored.tokens, /access-|refresh-/);
});

test('the link callback needs the same browser, the live state and the advertised issuer, once', async (t) => {
  const s = await setup(t);
  const failed = '/connections?upstream=failed';
  const flow = await s.startLink(alice, 'Work');
  assert.equal((await s.finish(flow, 'code-a', '__Host-picnic-upstream=' + randomToken())).headers.get('location'), failed);
  // The server says it returns its issuer, so a missing or different one fails and consumes the state.
  assert.equal((await s.finish(flow, 'code-a', flow.cookie, null)).headers.get('location'), failed);
  assert.equal((await s.finish(flow, 'code-a')).headers.get('location'), failed);
  const other = await s.startLink(alice, 'Work');
  assert.equal((await s.finish(other, 'code-a', other.cookie, 'https://evil.example')).headers.get('location'), failed);
  const second = await s.startLink(alice, 'Work');
  const link = s.handle(await s.finish(second, 'code-a'));
  assert.ok(link);
  assert.equal((await s.finish(second, 'code-a')).headers.get('location'), failed);
  assert.equal((await s.call('/api/upstreams/complete', { method: 'POST', headers: { Origin: 'https://elsewhere.example', cookie: second.cookie },
    body: JSON.stringify({ link }) }, alice)).status, 403);
  assert.equal((await s.complete(alice, second.cookie, randomToken())).status, 404);
  assert.equal((await s.complete(alice, second.cookie, link)).status, 200);
  assert.equal((await s.complete(alice, second.cookie, link)).status, 404);
  assert.equal((await s.post('/api/upstreams/link', { app_id: 'linear', label: 'X' }, { Origin: 'https://elsewhere.example' }, alice)).status, 403);
  assert.equal((await s.post('/api/upstreams/link', { app_id: 'unknown', label: 'X' }, {}, alice)).status, 400);
  assert.equal((await s.post('/api/upstreams/link', { app_id: 'linear', label: 'X' })).status, 401);
});

test('in a shared browser, a link started by one member cannot be completed for them by another', async (t) => {
  const s = await setup(t);
  const session = (member, id) => ({ ...member, session: id });
  const flow = await s.startLink(session(alice, 'alice-session-1'), 'Work');
  // Bob signs in on the same browser and authorizes his own Linear account.
  const link = s.handle(await s.finish(flow, 'code-b'));
  assert.equal((await s.complete(session(bob, 'bob-session'), flow.cookie, link)).status, 404);
  // His session consumed the flow, so Alice cannot complete it later.
  assert.equal((await s.complete(session(alice, 'alice-session-1'), flow.cookie, link)).status, 404);
  // If his completion never ran, Alice's later session still cannot take his code.
  const again = await s.startLink(session(alice, 'alice-session-1'), 'Work');
  const pending = s.handle(await s.finish(again, 'code-b'));
  assert.equal((await s.complete(session(alice, 'alice-session-2'), again.cookie, pending)).status, 404);
  // Two tabs keep separate flows; completing one leaves the other.
  const tabA = await s.startLink(session(alice, 'alice-session-3'), 'Tab A');
  const tabB = await s.startLink(session(alice, 'alice-session-3'), 'Tab B');
  const linkA = s.handle(await s.finish(tabA, 'code-a')), linkB = s.handle(await s.finish(tabB, 'code-a'));
  assert.equal((await s.complete(session(alice, 'alice-session-3'), tabA.cookie, linkA)).status, 200);
  assert.equal((await s.complete(session(alice, 'alice-session-3'), tabB.cookie, linkB)).status, 200);
  assert.deepEqual((await (await s.call('/api/upstreams', {}, bob)).json()).connections, []);
  assert.deepEqual((await (await s.call('/api/upstreams', {}, alice)).json()).connections.map((c) => c.label), ['Tab A', 'Tab B']);
});

test('OAuth metadata cannot send the hub outside the registered origins', async (t) => {
  const s = await setup(t);
  for (const metadata of [{ token_endpoint: 'https://elsewhere.example/token' }, { registration_endpoint: 'https://elsewhere.example/register' },
    { authorization_endpoint: 'https://elsewhere.example/authorize' }]) {
    s.linear.state.metadata = metadata;
    const r = await s.post('/api/upstreams/link', { app_id: 'linear', label: 'Work' }, {}, alice);
    assert.equal(r.status, 502, JSON.stringify(metadata));
  }
});

test('expired access tokens refresh once, and a refused sign-in asks the member to link again', async (t) => {
  const s = await setup(t);
  s.linear.state.expiresIn = 30;
  const work = await s.link(alice, 'Work', 'code-a');
  const token = await s.grant(alice, [s.pick(work, 'linear.list_issues')]);
  const refreshed = s.linear.state.refreshCount;
  assert.ok(refreshed >= 1);
  assert.equal((await s.run(token, 'linear__list_issues', { connection_id: 'linear:' + work, arguments: {} })).structuredContent.account, 'work');
  assert.ok(s.linear.state.refreshCount > refreshed);
  s.linear.state.refreshes.clear();
  const result = await s.run(token, 'linear__list_issues', { connection_id: 'linear:' + work, arguments: {} });
  assert.deepEqual([errorOf(result).code, errorOf(result).reason], ['access_denied', 'upstream_sign_in_required']);
});

test('oversized results are withheld and unrelayable schemas are skipped', async (t) => {
  const s = await setup(t);
  s.linear.state.extraTools = [{ name: 'list_teams', inputSchema: { type: 'object', $id: 'https://elsewhere.example/schema' } },
    { name: 'list_projects', inputSchema: { type: 'object', properties: { a: { $ref: 'https://elsewhere.example/x' } } } },
    { name: 'get_issue', inputSchema: { type: 'object', properties: { id: { $ref: '#/properties/other' }, other: { type: 'string' } } } }];
  const work = await s.link(alice, 'Work', 'code-a');
  const token = await s.grant(alice, [s.pick(work, 'linear.list_issues', 'linear.list_teams', 'linear.list_projects', 'linear.get_issue')]);
  const listed = await s.tools(token);
  assert.deepEqual(listed.map((tool) => tool.name), ['linear__get_issue', 'linear__list_issues', 'list_inboxes']);
  assert.equal(listed[0].inputSchema.properties.arguments.properties.id.$ref, '#/properties/arguments/properties/other');
  const result = await s.run(token, 'linear__list_issues', { connection_id: 'linear:' + work, arguments: { huge: true } });
  assert.deepEqual([errorOf(result).code, errorOf(result).reason], ['unsupported', 'upstream_result_too_large']);
});

test('concurrent calls with an expired token spend the refresh token once', async (t) => {
  const s = await setup(t);
  // Every issued token is inside the 60-second refresh margin.
  s.linear.state.expiresIn = 30;
  const work = await s.link(alice, 'Work', 'code-a');
  const token = await s.grant(alice, [s.pick(work, 'linear.list_issues')]);
  const before = s.linear.state.refreshCount;
  const results = await Promise.all([1, 2, 3].map(() =>
    s.run(token, 'linear__list_issues', { connection_id: 'linear:' + work, arguments: {} })));
  assert.ok(results.every((result) => result.structuredContent?.account === 'work'), JSON.stringify(results));
  assert.equal(s.linear.state.refreshCount, before + 1);
});

test('output references stay put and names that look like keywords are still schemas', async (t) => {
  const s = await setup(t);
  s.linear.state.extraTools = [{ name: 'get_issue',
    inputSchema: { type: 'object', properties: { default: { $ref: '#/properties/id' }, id: { type: 'string' } } },
    outputSchema: { type: 'object', properties: { issue: { $ref: '#/$defs/Issue' }, again: { $ref: '#/properties/issue' } },
      $defs: { Issue: { type: 'object' } } } }];
  const work = await s.link(alice, 'Work', 'code-a');
  const token = await s.grant(alice, [s.pick(work, 'linear.get_issue')]);
  const [tool] = (await s.tools(token)).filter((item) => item.name === 'linear__get_issue');
  assert.equal(tool.inputSchema.properties.arguments.properties.default.$ref, '#/properties/arguments/properties/id');
  assert.equal(tool.outputSchema.properties.again.$ref, '#/properties/issue');
  assert.equal(tool.outputSchema.properties.issue.$ref, '#/$defs/Issue');
});

test('narrowing a grant works while the upstream is down, and in-flight results follow the current approval', async (t) => {
  const s = await setup(t);
  const work = await s.link(alice, 'Work', 'code-a');
  const token = await s.grant(alice, [s.pick(work, 'linear.list_issues', 'linear.get_issue')]);
  const grants = (await (await s.call('/api/grants', {}, alice)).json()).grants;
  const url = '/api/grants/' + grants[0].id + '/permissions?app_id=linear&connection_id=' + work;
  const patch = (body) => s.call(url, { method: 'PATCH', headers: jsonHeaders, body: JSON.stringify(body) }, alice);
  s.linear.state.down = true;
  assert.equal((await patch({ previous_permissions: ['linear.list_issues', 'linear.get_issue'], permissions: ['linear.list_issues'] })).status, 204);
  assert.equal((await patch({ previous_permissions: ['linear.list_issues'], permissions: ['linear.list_issues', 'linear.get_issue'] })).status, 502);
  assert.equal((await patch({ previous_permissions: ['linear.list_issues'], permissions: ['linear.list_issues'], reapprove: true })).status, 502);
  s.linear.state.down = false;
  assert.equal((await s.run(token, 'linear__list_issues', { connection_id: 'linear:' + work, arguments: {} })).structuredContent.account, 'work');
  // The approval moves to a different schema while the upstream runs the call: its result is withheld.
  s.linear.state.onCall = () => s.db.prepare("UPDATE hub_connections SET pins=? WHERE app_id='linear'")
    .bind(JSON.stringify({ list_issues: 'f'.repeat(64) })).run();
  const result = await s.run(token, 'linear__list_issues', { connection_id: 'linear:' + work, arguments: {} });
  assert.equal(s.linear.state.calls.at(-1).account, 'work');
  assert.equal(errorOf(result).code, 'access_denied');
});

test('event streams in any line ending, empty events and mismatched IDs are handled', async (t) => {
  const s = await setup(t);
  const work = await s.link(alice, 'Work', 'code-a');
  const token = await s.grant(alice, [s.pick(work, 'linear.list_issues')]);
  const run = () => s.run(token, 'linear__list_issues', { connection_id: 'linear:' + work, arguments: {} });
  for (const framing of [
    (m) => 'event: message\rdata: ' + JSON.stringify(m) + '\r\r',
    (m) => 'data:\r\n\r\nevent: message\r\ndata: ' + JSON.stringify(m) + '\r\n\r\n',
    (m) => ': keepalive\n\ndata: ' + JSON.stringify({ jsonrpc: '2.0', method: 'notifications/progress', params: {} }) + '\n\ndata: ' + JSON.stringify(m) + '\n\n'
  ]) {
    s.linear.state.framing = framing;
    assert.equal((await run()).structuredContent?.account, 'work', framing.toString());
  }
  s.linear.state.wrongId = true;
  const stale = await run();
  assert.deepEqual([errorOf(stale).code, errorOf(stale).reason], ['temporarily_unavailable', 'invalid_upstream_response']);
});

test('definition names are names, and draft-07 schemas relay only when their meaning is unchanged', async (t) => {
  const s = await setup(t);
  s.linear.state.extraTools = [
    { name: 'get_issue', inputSchema: { $schema: 'http://json-schema.org/draft-07/schema#', type: 'object',
      properties: { id: { $ref: '#/definitions/default' } }, definitions: { default: { $ref: '#/properties/other' }, $ref: { type: 'string' } } } },
    { name: 'list_teams', inputSchema: { $schema: 'http://json-schema.org/draft-07/schema#', type: 'object',
      properties: { pair: { type: 'array', items: [{ type: 'string' }, { type: 'number' }] } } } },
    { name: 'list_projects', inputSchema: { $schema: 'https://example.org/custom', type: 'object' } }];
  const work = await s.link(alice, 'Work', 'code-a');
  const token = await s.grant(alice, [s.pick(work, 'linear.list_issues', 'linear.get_issue', 'linear.list_teams', 'linear.list_projects')]);
  const listed = await s.tools(token);
  assert.deepEqual(listed.map((tool) => tool.name), ['linear__get_issue', 'linear__list_issues', 'list_inboxes']);
  const definitions = listed[0].inputSchema.definitions;
  assert.equal(definitions.default.$ref, '#/properties/arguments/properties/other');
  assert.deepEqual(definitions.$ref, { type: 'string' });
  assert.equal(listed[0].inputSchema.$schema, undefined);
});

test('a WhatsApp-free grant call resolves only the selected upstream account', async (t) => {
  const s = await setup(t);
  const work = await s.link(alice, 'Work', 'code-a');
  const personal = await s.link(alice, 'Personal', 'code-b');
  const token = await s.grant(alice, [s.pick(work, 'linear.list_issues'), s.pick(personal, 'linear.list_issues')]);
  // Expire both snapshots, then call one account: only that account is asked.
  await s.db.prepare('UPDATE hub_upstream_connections SET snapshot_at=0').run();
  const before = s.linear.state.calls.length;
  assert.equal((await s.run(token, 'linear__list_issues', { connection_id: 'linear:' + work, arguments: {} })).structuredContent.account, 'work');
  assert.equal(s.linear.state.calls.length, before + 1);
  const stale = await s.db.prepare('SELECT snapshot_at FROM hub_upstream_connections WHERE connection_id=?').bind(personal).first();
  assert.equal(stale.snapshot_at, 0);
});

test('a stale plain name cannot reach a different approved schema, and a changed tool explains itself', async (t) => {
  const s = await setup(t);
  const work = await s.link(alice, 'Work', 'code-a');
  const personal = await s.link(alice, 'Personal', 'code-b');
  const token = await s.grant(alice, [s.pick(work, 'linear.list_issues'), s.pick(personal, 'linear.list_issues')]);
  // Discovery has already cached the changed schema; the cached name still explains what to do.
  s.linear.state.schemas.personal = { type: 'object', properties: { changed: { type: 'string' } } };
  await s.db.prepare('UPDATE hub_upstream_connections SET snapshot_at=0').run();
  assert.deepEqual((await s.tools(token)).map((tool) => tool.name), ['linear__list_issues', 'list_inboxes']);
  const explained = await s.run(token, 'linear__list_issues', { connection_id: 'linear:' + personal, arguments: {} });
  assert.deepEqual([errorOf(explained).code, errorOf(explained).reason], ['access_denied', 'upstream_tool_changed']);
  const grants = (await (await s.call('/api/grants', {}, alice)).json()).grants;
  const url = '/api/grants/' + grants[0].id + '/permissions?app_id=linear&connection_id=' + personal;
  assert.equal((await s.call(url, { method: 'PATCH', headers: jsonHeaders,
    body: JSON.stringify({ previous_permissions: ['linear.list_issues'], permissions: ['linear.list_issues'], reapprove: true }) }, alice)).status, 204);
  // The plain name now means nothing on either account.
  for (const id of [work, personal])
    assert.equal(errorOf(await s.run(token, 'linear__list_issues', { connection_id: 'linear:' + id, arguments: {} })).code, 'access_denied');
});

test('a concurrent reapproval is not undone by narrowing in another tab', async (t) => {
  const s = await setup(t);
  const work = await s.link(alice, 'Work', 'code-a');
  await s.grant(alice, [s.pick(work, 'linear.list_issues', 'linear.get_issue')]);
  const grants = (await (await s.call('/api/grants', {}, alice)).json()).grants;
  const url = '/api/grants/' + grants[0].id + '/permissions?app_id=linear&connection_id=' + work;
  const both = ['linear.list_issues', 'linear.get_issue'];
  // Tab one loads, tab two reapproves a changed schema, then tab one narrows.
  const before = await s.db.prepare('SELECT pins FROM hub_connections').first();
  s.linear.state.schemas.work = { type: 'object', properties: { changed: { type: 'string' } } };
  assert.equal((await s.call(url, { method: 'PATCH', headers: jsonHeaders,
    body: JSON.stringify({ previous_permissions: both, permissions: both, reapprove: true }) }, alice)).status, 204);
  const after = await s.db.prepare('SELECT pins FROM hub_connections').first();
  assert.notEqual(before.pins, after.pins);
  // Simulate tab one's write, which read the old pins.
  const stale = await s.db.prepare('UPDATE hub_connections SET permissions=?,pins=? WHERE permissions=? AND pins IS ?')
    .bind(JSON.stringify(['linear.list_issues']), before.pins, JSON.stringify(both), before.pins).run();
  assert.equal(stale.meta.changes, 0);
});

test('draft-07 references with siblings are skipped, and a property called dependencies is a name', async (t) => {
  const s = await setup(t);
  const draft = 'http://json-schema.org/draft-07/schema#';
  s.linear.state.extraTools = [
    { name: 'get_issue', inputSchema: { $schema: draft, type: 'object', properties: { id: { $ref: '#/definitions/Id', minLength: 3 } },
      definitions: { Id: { type: 'string' } } } },
    { name: 'list_teams', inputSchema: { $schema: draft, type: 'object', properties: { dependencies: { type: 'string' } } } }];
  const work = await s.link(alice, 'Work', 'code-a');
  const token = await s.grant(alice, [s.pick(work, 'linear.list_issues', 'linear.get_issue', 'linear.list_teams')]);
  assert.deepEqual((await s.tools(token)).map((tool) => tool.name), ['linear__list_issues', 'linear__list_teams', 'list_inboxes']);
});

test('a CR-only event is answered while the stream stays open', async (t) => {
  const s = await setup(t);
  const work = await s.link(alice, 'Work', 'code-a');
  const token = await s.grant(alice, [s.pick(work, 'linear.list_issues')]);
  const original = s.linear.state.framing;
  s.linear.state.openStream = true;
  s.linear.state.framing = (m) => 'data: ' + JSON.stringify(m) + '\r\r';
  const result = await s.run(token, 'linear__list_issues', { connection_id: 'linear:' + work, arguments: {} });
  assert.equal(result.structuredContent?.account, 'work');
  s.linear.state.framing = original;
});

test('a token refused after initialization is refreshed for discovery and marked stale after a call', async (t) => {
  const s = await setup(t);
  const work = await s.link(alice, 'Work', 'code-a');
  const token = await s.grant(alice, [s.pick(work, 'linear.list_issues')]);
  const before = s.linear.state.refreshCount;
  s.linear.state.refuseAfterInit = 'tools/list';
  assert.equal((await s.run(token, 'linear__list_issues', { connection_id: 'linear:' + work, arguments: {} })).structuredContent.account, 'work');
  assert.equal(s.linear.state.refreshCount, before + 1);
  s.linear.state.refuseAfterInit = 'tools/call';
  const refused = await s.run(token, 'linear__list_issues', { connection_id: 'linear:' + work, arguments: {} });
  assert.equal(errorOf(refused).reason, 'upstream_error');
  const calls = s.linear.state.calls.length;
  assert.equal((await s.run(token, 'linear__list_issues', { connection_id: 'linear:' + work, arguments: {} })).structuredContent.account, 'work');
  assert.equal(s.linear.state.refreshCount, before + 2);
  assert.equal(s.linear.state.calls.length, calls + 1);
});
