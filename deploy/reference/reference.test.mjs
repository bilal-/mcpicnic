import test from 'node:test';
import assert from 'node:assert/strict';
import { randomBytes, createHash } from 'node:crypto';
import { readFile, readdir } from 'node:fs/promises';
import { basename } from 'node:path';
import { build } from 'esbuild';
import { Miniflare, convertV4MiniflareOptions } from 'miniflare';

const origin = 'https://owner.example.org';
const ownerKey = randomBytes(32).toString('hex');
const redirect = 'https://claude.ai/api/mcp/auth_callback';

test('operator pairs accounts and authorizes a revocable Claude connector', async (t) => {
  const script = await build({
    stdin: {
      contents:
        "import {route} from './worker.mjs'; export default {fetch(req,env){return route(req,env,(url,init)=>env.TEST_ADAPTER.fetch(url,init))}}",
      resolveDir: process.cwd(),
    },
    bundle: true,
    write: false,
    format: 'esm',
    platform: 'browser',
    target: 'es2022',
  });
  const mf = new Miniflare(
    convertV4MiniflareOptions({
      modules: true,
      script: script.outputFiles[0].text,
      compatibilityDate: '2026-10-08',
      d1Databases: ['AUTH'],
      bindings: {
        HUB_ORIGIN: origin,
        OWNER_KEY: ownerKey,
        WHATSAPP_ADAPTER_ORIGIN: 'https://adapter.invalid',
        WHATSAPP_ADAPTER_TOKEN: 'fixture-only',
      },
      serviceBindings: {
        TEST_ADAPTER: async (req) => {
          assert.equal(req.headers.get('Authorization'), 'Bearer fixture-only');
          assert.match(req.headers.get('X-MCPicnic-Owner'), /^[0-9a-f]{64}$/);
          const path = new URL(req.url).pathname;
          if (path === '/v1/connections')
            return Response.json({
              connections: [{ label: 'Pilot fixture', connection_id: 'alpha', status: 'ready' }],
            });
          if (path === '/v1/pairings' && req.method === 'POST') {
            const request = await req.json();
            if (request.label === 'Reference test') assert.deepEqual(request, { label: 'Reference test' });
            else assert.deepEqual(request, { label: 'Import fixture', history: { catalogue: true, text_days: 7 } });
            return Response.json(
              {
                attempt_id: 'test',
                status: 'pending',
                history: request.history ?? {catalogue: false, text_days: 0},
                challenge: { method: 'qr', payload: 'fixture' },
              },
              { status: 201 },
            );
          }
          if (path === '/v1/connections/alpha/history' && req.method === 'DELETE')
            return new Response(null, { status: 204 });
          throw Error('Unexpected fixture path ' + path);
        },
      },
    }),
  );
  t.after(() => mf.dispose());
  const db = await mf.getD1Database('AUTH');
  // Apply owner and hub migrations in the filename order D1 uses for dist-migrations/.
  const migrations = [];
  for (const dir of ['migrations', '../../hub/migrations'])
    for (const name of await readdir(dir)) if (name.endsWith('.sql')) migrations.push(dir + '/' + name);
  migrations.sort((a, b) => (basename(a) < basename(b) ? -1 : basename(a) > basename(b) ? 1 : 0));
  assert.equal(new Set(migrations.map((m) => basename(m))).size, migrations.length, 'duplicate migration name');
  for (const name of migrations) {
    for (const sql of (await readFile(name, 'utf8')).split(';').filter((s) => s.trim()))
      await db.prepare(sql).run();
  }
  const call = (path, options = {}) =>
    mf.dispatchFetch(origin + path, { redirect: 'manual', ...options });
  const post = (body, cookie = '') => ({
    method: 'POST',
    headers: { origin, cookie, 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
  assert.equal((await call('/manage/connections')).status, 401);
  assert.equal((await call('/owner/sign-in', post({ key: 'invalid' }))).status, 403);
  const signedIn = await call('/owner/sign-in', post({ key: ownerKey }));
  assert.equal(signedIn.status, 200);
  const session = signedIn.headers.get('set-cookie').split(';')[0];
  const pairing = await call('/manage/pairings', post({ label: 'Reference test' }, session));
  assert.equal(pairing.status, 201, await pairing.text());
  const withImport = await call('/manage/pairings', post({label: 'Import fixture', history: {catalogue: true, text_days: 7}}, session));
  assert.equal(withImport.status, 201);
  assert.deepEqual((await withImport.json()).history, {catalogue: true, text_days: 7});
  for (const history of [null, 'on', {catalogue: false, text_days: 7}, {catalogue: true, text_days: 365}]) {
    assert.equal((await call('/manage/pairings', post({label: 'Invalid', history}, session))).status, 400);
  }
  const accountList = await call('/manage/connections', { headers: { cookie: session } });
  assert.equal((await accountList.json()).connections.length, 1);
  const forged = post({ label: 'Other' }, session);
  forged.headers.origin = 'https://foreign.invalid';
  assert.equal((await call('/manage/pairings', forged)).status, 403);
  assert.equal((await call('/mcp', post({}))).status, 401);
  const client = await (
    await call(
      '/oauth/register',
      post({ redirect_uris: [redirect], token_endpoint_auth_method: 'none' }),
    )
  ).json();
  assert.ok(client.client_id);
  const verifier = randomBytes(32).toString('base64url');
  const params = new URLSearchParams({
    client_id: client.client_id,
    redirect_uri: redirect,
    response_type: 'code',
    code_challenge_method: 'S256',
    code_challenge: createHash('sha256').update(verifier).digest('base64url'),
    resource: origin + '/mcp',
    state: 'state',
  });
  const authorize = await call('/oauth/authorize?' + params);
  assert.equal(authorize.status, 302);
  const consentId = new URL(authorize.headers.get('location'), origin).searchParams.get('request');
  const cookies = session + '; ' + authorize.headers.get('set-cookie').split(';')[0];
  const preview = await call('/api/consent?request=' + consentId, { headers: { cookie: cookies } });
  assert.equal((await preview.json()).accounts[0].label, 'Pilot fixture');
  const approved = await call(
    '/api/consent',
    post(
      {
        request: consentId,
        decision: 'allow',
        connections: [
          { app_id: 'whatsapp', connection_id: 'alpha', permissions: ['messaging.read'] },
        ],
      },
      cookies,
    ),
  );
  const callback = new URL((await approved.json()).redirect);
  assert.equal(callback.origin + callback.pathname, redirect);
  assert.equal(callback.searchParams.get('state'), 'state');
  const tokens = await (
    await call('/oauth/token', {
      method: 'POST',
      body: new URLSearchParams({
        client_id: client.client_id,
        redirect_uri: redirect,
        grant_type: 'authorization_code',
        code: callback.searchParams.get('code'),
        code_verifier: verifier,
        resource: origin + '/mcp',
      }),
    })
  ).json();
  assert.ok(tokens.access_token);
  const rpc = async (method, params = {}) =>
    call('/mcp', {
      method: 'POST',
      headers: {
        Authorization: 'Bearer ' + tokens.access_token,
        'Content-Type': 'application/json',
        Accept: 'application/json, text/event-stream',
      },
      body: JSON.stringify({ jsonrpc: '2.0', id: 1, method, params }),
    });
  const listed = await (await rpc('tools/list')).json();
  assert.deepEqual(listed.result.tools.map((tool) => tool.name).sort(), [
    'list_inboxes',
    'list_threads',
    'read_thread',
    'search_messages',
  ]);
  const erase = (cookie, requestOrigin) => call('/manage/connections/alpha/history',
    { method: 'DELETE', headers: { origin: requestOrigin, cookie } });
  assert.equal((await erase('', origin)).status, 401);
  assert.equal((await erase(session, 'https://foreign.invalid')).status, 403);
  assert.equal((await call('/manage/connections/alpha/history', {headers:{cookie:session}})).status, 405);
  assert.equal((await call('/manage/pairings/alpha/history', {method:'DELETE',headers:{origin,cookie:session}})).status, 404);
  assert.equal((await erase(session, origin)).status, 204);
  const inboxes = await (await rpc('tools/call', { name: 'list_inboxes', arguments: {} })).json();
  assert.equal(inboxes.result.structuredContent.inboxes[0].label, 'Pilot fixture');
  const grants = await (await call('/api/grants', { headers: { cookie: session } })).json();
  assert.equal(
    (
      await call('/api/grants/' + grants.grants[0].id, {
        method: 'DELETE',
        headers: { origin, cookie: session },
      })
    ).status,
    204,
  );
  assert.equal((await rpc('tools/list')).status, 401);
  assert.equal((await call('/owner/sign-out', post({}, session))).status, 200);
  assert.equal((await call('/owner/session', { headers: { cookie: session } })).status, 401);
});

test('operator sign-in and OAuth registration are limited per client IP when HUB_RATE_LIMIT is bound', async (t) => {
  const script = await build({
    stdin: { contents: "export { default } from './worker.mjs';", resolveDir: process.cwd() },
    bundle: true,
    write: false,
    format: 'esm',
    platform: 'browser',
    target: 'es2022',
  });
  const mf = new Miniflare(
    convertV4MiniflareOptions({
      modules: true,
      script: script.outputFiles[0].text,
      compatibilityDate: '2026-10-08',
      d1Databases: ['AUTH'],
      ratelimits: { HUB_RATE_LIMIT: { namespace_id: '1001', simple: { limit: 2, period: 60 } } },
      bindings: { HUB_ORIGIN: origin, OWNER_KEY: ownerKey },
    }),
  );
  t.after(() => mf.dispose());
  const signIn = (ip) =>
    mf.dispatchFetch(origin + '/owner/sign-in', {
      method: 'POST',
      headers: { origin, 'CF-Connecting-IP': ip, 'Content-Type': 'application/json' },
      body: JSON.stringify({ key: 'invalid' }),
    });
  assert.deepEqual(
    [(await signIn('192.0.2.1')).status, (await signIn('192.0.2.1')).status, (await signIn('192.0.2.1')).status],
    [403, 403, 429],
  );
  assert.equal((await signIn('192.0.2.2')).status, 403);
  const register = () =>
    mf.dispatchFetch(origin + '/oauth/register', {
      method: 'POST',
      headers: { 'CF-Connecting-IP': '192.0.2.1', 'Content-Type': 'application/json' },
      body: '{}',
    });
  assert.deepEqual([(await register()).status, (await register()).status, (await register()).status], [400, 400, 429]);
});

test('the build can run again and drops files removed from source', async () => {
  const { execFileSync } = await import('node:child_process');
  const { writeFile, access } = await import('node:fs/promises');
  execFileSync(process.execPath, ['build.mjs']);
  await writeFile('dist/removed-from-source.html', 'stale');
  await writeFile('dist-migrations/9999_removed.sql', '-- stale');
  execFileSync(process.execPath, ['build.mjs']);
  execFileSync(process.execPath, ['build.mjs']);
  await assert.rejects(access('dist/removed-from-source.html'));
  await assert.rejects(access('dist-migrations/9999_removed.sql'));
  await access('dist/qrcode.mjs');
});
