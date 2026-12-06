import { oauth } from './oauth.mjs';
import { mcp } from './mcp.mjs';
import { json } from './common.mjs';
export { consentRequestId, forgetConnection } from './oauth.mjs';

const endpoints = new Set([
  '/mcp',
  '/.well-known/oauth-authorization-server',
  '/.well-known/oauth-protected-resource',
  '/.well-known/oauth-protected-resource/mcp',
  '/oauth/register',
  '/oauth/authorize',
  '/oauth/token',
  '/oauth/revoke',
  '/api/consent',
  '/api/grants'
]);
export const needsHubAccount = (path) =>
  path === '/api/consent' || path === '/api/grants' || path.startsWith('/api/grants/');
export const isHubRoute = (path) => endpoints.has(path) || path.startsWith('/api/grants/');
// Anonymous endpoints are limited per path and client IP when the deployment binds HUB_RATE_LIMIT.
export async function rateLimited(request, env, path) {
  if (!env.HUB_RATE_LIMIT) return null;
  const key = path + '/' + (request.headers.get('CF-Connecting-IP') || 'unknown');
  if ((await env.HUB_RATE_LIMIT.limit({ key })).success) return null;
  return json({ error: 'temporarily_unavailable' }, 429, { 'Retry-After': '60' });
}
// The host authenticates the browser and passes its verified subject to member endpoints only.
// OAuth token and MCP endpoints always establish their own client/bearer identity.
export async function handleHub(request, env, account = null, adapterFetch = fetch) {
  const url = new URL(request.url);
  if ((env.HUB_ORIGIN && url.origin !== env.HUB_ORIGIN) || !isHubRoute(url.pathname)) return json({}, 404);
  try {
    if (['/oauth/register', '/oauth/authorize', '/oauth/token'].includes(url.pathname)) {
      const limited = await rateLimited(request, env, url.pathname);
      if (limited) return limited;
    }
    return url.pathname === '/mcp'
      ? await mcp(request, env, adapterFetch)
      : await oauth(request, env, account, adapterFetch);
  } catch {
    return json({ error: 'temporarily_unavailable' }, 503);
  }
}
