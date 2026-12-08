import { oauth } from './oauth.mjs';
import { mcp } from './mcp.mjs';
import { json } from './common.mjs';
import { upstreamRoutes } from './upstream.mjs';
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
  '/api/grants',
  '/api/upstreams',
  '/api/upstreams/link',
  '/api/upstreams/complete',
  '/api/upstreams/callback'
]);
const upstreamPath = (path) => path === '/api/upstreams' || path.startsWith('/api/upstreams/');
// The upstream callback arrives by cross-site redirect and is bound by its own state and cookie.
export const needsHubAccount = (path) =>
  path === '/api/consent' || path === '/api/grants' || path.startsWith('/api/grants/') ||
  (upstreamPath(path) && path !== '/api/upstreams/callback');
export const isHubRoute = (path) => endpoints.has(path) || path.startsWith('/api/grants/') || upstreamPath(path);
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
    if (['/oauth/register', '/oauth/authorize', '/oauth/token', '/api/upstreams/callback'].includes(url.pathname)) {
      const limited = await rateLimited(request, env, url.pathname);
      if (limited) return limited;
    }
    if (upstreamPath(url.pathname)) return await upstreamRoutes(request, env, account, adapterFetch);
    return url.pathname === '/mcp'
      ? await mcp(request, env, adapterFetch)
      : await oauth(request, env, account, adapterFetch);
  } catch {
    return json({ error: 'temporarily_unavailable' }, 503);
  }
}
