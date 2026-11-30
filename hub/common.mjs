export const now = () => Math.floor(Date.now() / 1000);
export const randomToken = () =>
  Array.from(crypto.getRandomValues(new Uint8Array(32)), (n) => n.toString(16).padStart(2, '0')).join('');
export const validToken = (value) => typeof value === 'string' && /^[a-f0-9]{64}$/.test(value);
export const validConnection = (value) => typeof value === 'string' && /^[a-zA-Z0-9_-]{1,128}$/.test(value);
export const query = (db, sql, ...values) => db.prepare(sql).bind(...values);
export const json = (body, status = 200, headers = {}) =>
  Response.json(body, {
    status,
    headers: {
      'Cache-Control': 'private, no-store',
      'X-Content-Type-Options': 'nosniff',
      'Referrer-Policy': 'no-referrer',
      ...headers
    }
  });
export const empty = (status, headers = {}) =>
  new Response(null, {
    status,
    headers: { 'Cache-Control': 'private, no-store', 'Referrer-Policy': 'no-referrer', ...headers }
  });
export async function hash(value) {
  const bytes = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(value));
  return Array.from(new Uint8Array(bytes), (n) => n.toString(16).padStart(2, '0')).join('');
}
export async function challenge(verifier) {
  const bytes = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(verifier));
  return btoa(String.fromCharCode(...new Uint8Array(bytes)))
    .replaceAll('+', '-')
    .replaceAll('/', '_')
    .replaceAll('=', '');
}
// Bound actual bytes even for chunked HTTP where Content-Length is absent.
export async function readBody(request, maxBytes, type) {
  if (
    !request.body ||
    (type && request.headers.get('content-type')?.split(';')[0].trim() !== type) ||
    Number(request.headers.get('content-length')) > maxBytes
  )
    throw new Error('Invalid body');
  const reader = request.body.getReader();
  let size = 0;
  const chunks = [];
  for (;;) {
    const { value, done } = await reader.read();
    if (done) break;
    size += value.byteLength;
    if (size > maxBytes) {
      await reader.cancel();
      throw new Error('Body too large');
    }
    chunks.push(value);
  }
  const bytes = new Uint8Array(size);
  let pos = 0;
  for (const chunk of chunks) {
    bytes.set(chunk, pos);
    pos += chunk.byteLength;
  }
  return new TextDecoder('utf-8', { fatal: true }).decode(bytes);
}
export async function jsonBody(request, maxBytes) {
  return JSON.parse(await readBody(request, maxBytes, 'application/json'));
}
