import { handleHub, isHubRoute, needsHubAccount, forgetConnection, rateLimited } from '../../hub/index.mjs';
import { hash, randomToken, validToken, json, readBody } from '../../hub/common.mjs';

const sessionName = '__Host-mcpicnic-owner';
const lifetime = 8 * 3600;
const now = () => Math.floor(Date.now() / 1000);

async function currentOwner(request, env) {
  const token = request.headers
    .get('Cookie')
    ?.split(';')
    .map((v) => v.trim())
    .find((v) => v.startsWith(sessionName + '='))
    ?.slice(sessionName.length + 1);
  if (!validToken(token)) return null;
  const tokenHash = await hash(token);
  const owner = await env.AUTH.prepare(
    "SELECT google_subject FROM invites WHERE email='owner' AND EXISTS (SELECT 1 FROM owner_sessions WHERE token_hash=? AND expires_at>?)",
  )
    .bind(tokenHash, now())
    .first();
  // The session ID lets the hub bind an account link to the session that started it.
  return owner && { ...owner, session: tokenHash };
}

async function authenticate(request, env) {
  if (request.method !== 'POST') return json({}, 405);
  const { key } = JSON.parse(await readBody(request, 512, 'application/json'));
  if (!validToken(env.OWNER_KEY) || !validToken(key)) return json({}, 403);
  const expected = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(env.OWNER_KEY));
  const supplied = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(key));
  if (!crypto.subtle.timingSafeEqual(expected, supplied)) return json({}, 403);
  const token = randomToken();
  await env.AUTH.batch([
    env.AUTH.prepare('DELETE FROM owner_sessions WHERE expires_at<=?').bind(now()),
    env.AUTH.prepare('INSERT INTO owner_sessions VALUES (?,?)').bind(
      await hash(token),
      now() + lifetime,
    ),
  ]);
  return json({}, 200, {
    'Set-Cookie':
      sessionName +
      '=' +
      token +
      '; Secure; HttpOnly; SameSite=Strict; Path=/; Max-Age=' +
      lifetime,
  });
}

async function management(request, env, owner, path, fetcher) {
  const match = /^\/manage\/(pairings|connections)(?:\/([A-Za-z0-9_-]{1,128}))?(\/history)?$/.exec(path);
  if (!match) return json({}, 404);
  const [, resource, id, historyPath] = match;
  if (historyPath && (resource !== 'connections' || !id)) return json({}, 404);
  const methods =
    resource === 'pairings'
      ? id
        ? id === 'current'
          ? ['GET']
          : ['GET', 'DELETE']
        : ['POST']
      : id
        ? ['DELETE']
        : ['GET'];
  if (!methods.includes(request.method)) return json({}, 405);
  const origin = new URL(env.WHATSAPP_ADAPTER_ORIGIN);
  if (
    origin.protocol !== 'https:' ||
    origin.href !== origin.origin + '/' ||
    !env.WHATSAPP_ADAPTER_TOKEN
  )
    return json({}, 503);
  const headers = {
    Authorization: 'Bearer ' + env.WHATSAPP_ADAPTER_TOKEN,
    'X-MCPicnic-Owner': await hash('mcpicnic:whatsapp:' + owner.google_subject),
  };
  let body;
  if (request.method === 'POST') {
    const data = JSON.parse(await readBody(request, 1024, 'application/json'));
    const label = data?.label;
    if (typeof label !== 'string' || !label.trim() || [...label].length > 64) return json({}, 400);
    const history = data.history;
    if (history !== undefined && (
      !history || typeof history.catalogue !== 'boolean' ||
      ![0, 7, 30].includes(history.text_days) || (!history.catalogue && history.text_days !== 0) ||
      Object.keys(history).some(key => !['catalogue', 'text_days'].includes(key))
    )) return json({}, 400);
    body = JSON.stringify({ label: label.trim(), history });
    headers['Content-Type'] = 'application/json';
  }
  const response = await fetcher(new URL('/v1/' + resource + (id ? '/' + id : '') + (historyPath || ''), origin), {
    headers,
    body,
    method: request.method,
    redirect: 'manual',
    signal: AbortSignal.timeout(30000),
  });
  if (
    resource === 'connections' && !historyPath &&
    id &&
    request.method === 'DELETE' &&
    (response.ok || response.status === 502)
  ) {
    await forgetConnection(env.AUTH, owner.google_subject, 'whatsapp', id);
  }
  if (response.status === 204)
    return new Response(null, { status: 204, headers: { 'Cache-Control': 'no-store' } });
  if (response.status >= 300 && response.status < 400) return json({}, 503);
  if (!response.ok)
    return json(
      { error: response.status === 502 && !historyPath ? 'check_linked_devices' : 'request_failed' },
      response.status,
    );
  return json(
    JSON.parse(await readBody(response, 256 * 1024, 'application/json')),
    response.status,
  );
}

const policy =
  "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'none'";
export async function route(request, env, fetcher = fetch) {
  const { origin, pathname } = new URL(request.url);
  if (origin !== env.HUB_ORIGIN) return json({}, 404);
  if (isHubRoute(pathname)) {
    const account = needsHubAccount(pathname) ? await currentOwner(request, env) : null;
    return handleHub(request, env, account, fetcher);
  }
  if (
    request.method !== 'GET' &&
    request.method !== 'HEAD' &&
    request.headers.get('Origin') !== origin
  )
    return json({}, 403);
  if (pathname === '/owner/sign-in') return (await rateLimited(request, env, pathname)) || authenticate(request, env);
  if (
    pathname.startsWith('/manage/') ||
    pathname === '/owner/session' ||
    pathname === '/owner/sign-out'
  ) {
    const account = await currentOwner(request, env);
    if (!account) return json({}, 401);
    if (pathname === '/owner/session' && request.method === 'GET') return json({ signedIn: true });
    if (pathname === '/owner/sign-out' && request.method === 'POST') {
      const cookie = request.headers
        .get('Cookie')
        .split(';')
        .map((v) => v.trim())
        .find((v) => v.startsWith(sessionName + '='));
      await env.AUTH.prepare('DELETE FROM owner_sessions WHERE token_hash=?')
        .bind(await hash(cookie.slice(sessionName.length + 1)))
        .run();
      return json({}, 200, {
        'Set-Cookie': sessionName + '=; Secure; HttpOnly; SameSite=Strict; Path=/; Max-Age=0',
      });
    }
    return management(request, env, account, pathname, fetcher);
  }
  if (!['GET', 'HEAD'].includes(request.method)) return json({}, 405);
  const asset = await env.ASSETS.fetch(
    pathname === '/consent' || pathname === '/sign-in' || pathname === '/connections'
      ? new Request(origin + '/', request)
      : request,
  );
  const response = new Response(asset.body, asset);
  response.headers.set('Content-Security-Policy', policy);
  response.headers.set('Referrer-Policy', 'no-referrer');
  response.headers.set('Cache-Control', 'private, no-store');
  return response;
}
export default {
  async fetch(request, env) {
    try {
      return await route(request, env);
    } catch (error) {
      return json({}, error instanceof SyntaxError ? 400 : 503);
    }
  },
};
