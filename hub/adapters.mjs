import { hash, readBody, validConnection } from './common.mjs';
import { apps } from './catalog.mjs';
import { adapterReason, failure, knownError, knownReason, success } from './results.mjs';
import { presentWhatsapp, whatsappRefusal, whatsappHint } from './whatsapp.mjs';

export const historicalItemReads = new Set([
  'whatsapp_list_message_items', 'whatsapp_poll_results', 'whatsapp_download_media', 'get_message_receipt'
]);
export const richReferenceReads = new Set([
  'whatsapp_read_history', 'whatsapp_request_older_history', 'whatsapp_history_details',
  'whatsapp_request_history_items', 'get_message_receipt'
]);

// New provider implementations register here. The HTTP origin and credentials are deployment configuration.
async function whatsappRequest(env, subject, path, fetcher, grant, body, access = {}) {
  const upstream = new URL(env.WHATSAPP_ADAPTER_ORIGIN);
  if (upstream.protocol !== 'https:' || upstream.href !== upstream.origin + '/' || !env.WHATSAPP_ADAPTER_TOKEN)
    throw Error('Unconfigured adapter');
  const headers = {
    Authorization: 'Bearer ' + env.WHATSAPP_ADAPTER_TOKEN,
    Accept: 'application/json',
    'X-MCPicnic-Owner': await hash('mcpicnic:whatsapp:' + subject)
  };
  if (grant) headers['X-MCPicnic-Grant'] = grant;
  if (access.directoryCapability) headers['X-MCPicnic-Directory-Capability'] = access.directoryCapability;
  if (access.targetCapabilities?.length) headers['X-MCPicnic-Target-Capabilities'] = access.targetCapabilities.join(' ');
  const operation = path.split('/').at(-1);
  if (!body?.cursor && (operation === 'whatsapp_read_history' || operation === 'whatsapp_request_history_items' ||
    (operation === 'whatsapp_history_details' && body?.conversation_id))) headers['X-MCPicnic-History-Wait'] = '1';
  if (['whatsapp_read_history','whatsapp_search_history','whatsapp_list_history_chats'].includes(operation))
    headers['X-MCPicnic-History-Status'] = '1';
  if (historicalItemReads.has(operation) && access.historyRef)
    headers['X-MCPicnic-History-Read'] = '1';
  if (access.contactRef && ((operation === 'whatsapp_request_history_items' && access.richRead) ||
      (historicalItemReads.has(operation) && access.historyRef)))
    headers['X-MCPicnic-Contact-Reference'] = '1';
  if (access.richRead && richReferenceReads.has(operation))
    headers['X-MCPicnic-Rich-Read'] = '1';
  if (access.messageRead && ['whatsapp_list_observed_pins', 'whatsapp_read_history', 'whatsapp_request_older_history', 'whatsapp_history_details'].includes(operation))
    headers['X-MCPicnic-Message-Read'] = '1';
  if (body) headers['Content-Type'] = 'application/json';
  return fetcher(new URL(path, upstream), {
    method: body ? 'POST' : 'GET',
    headers,
    body: body && JSON.stringify(body),
    redirect: 'manual',
    cache: 'no-store',
    signal: AbortSignal.timeout(25000)
  });
}
export const providers = {
  whatsapp: {
    configured: (env) => Boolean(env.WHATSAPP_ADAPTER_ORIGIN && env.WHATSAPP_ADAPTER_TOKEN),
    request: whatsappRequest
  }
};
export async function connections(env, subject, fetcher, appIds = Object.keys(providers)) {
  const lists = await Promise.all(
    [...new Set(appIds)]
      .filter((id) => providers[id]?.configured(env))
      .map(async (appId) => {
        const response = await providers[appId].request(env, subject, '/v1/connections', fetcher);
        if (!response.ok) throw Error('Unavailable adapter');
        const data = JSON.parse(await readBody(response, 256 * 1024, 'application/json'));
        if (
          !Array.isArray(data.connections) ||
          data.connections.some(
            (row) =>
              !validConnection(row?.connection_id) ||
              typeof row.label !== 'string' ||
              !['ready', 'offline', 'needs_pairing'].includes(row.status)
          )
        )
          throw Error('Invalid adapter response');
        return data.connections.map(({ connection_id, label, status }) => ({
          app_id: appId,
          connection_id,
          label,
          status
        }));
      })
  );
  return lists.flat();
}
// Only the small, declarative JSON Schema vocabulary used by the built-in tool catalog is accepted.
export function matches(value, schema) {
  if (Object.hasOwn(schema, 'const')) return value === schema.const;
  if (schema.enum) return schema.enum.includes(value);
  switch (schema.type) {
    case 'object':
      return (
        value !== null &&
        typeof value === 'object' &&
        !Array.isArray(value) &&
        (schema.required ?? []).every((k) => Object.hasOwn(value, k)) &&
        Object.entries(value).every(
          ([k, v]) => Object.hasOwn(schema.properties ?? {}, k) && matches(v, schema.properties[k])
        )
      );
    case 'array':
      return (
        Array.isArray(value) &&
        (!schema.minItems || value.length >= schema.minItems) &&
        (schema.maxItems === undefined || value.length <= schema.maxItems) &&
        (!schema.uniqueItems || new Set(value).size === value.length) &&
        value.every((v) => matches(v, schema.items))
      );
    case 'boolean':
      return typeof value === 'boolean';
    case 'number':
      return Number.isFinite(value) && value >= (schema.minimum ?? -Infinity) && value <= (schema.maximum ?? Infinity);
    case 'integer':
      return (
        Number.isSafeInteger(value) &&
        value >= (schema.minimum ?? -Infinity) &&
        value <= (schema.maximum ?? Infinity)
      );
    case 'string': {
      if (typeof value !== 'string') return false;
      const length = /[\u{10000}-\u{10FFFF}]/u.test(value)
        ? Array.from(value).length : value.length;
      if (length < (schema.minLength ?? 0) || length > (schema.maxLength ?? Infinity)) return false;
      if (schema.pattern && !new RegExp(schema.pattern).test(value)) return false;
      if (!schema.format) return true;
      return (
        schema.format === 'date-time' &&
        /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/i.test(value) &&
        Number.isFinite(Date.parse(value))
      );
    }
    default:
      return false;
  }
}
export async function execute(env, grant, row, name, args, fetcher, access) {
  const mutating = row.operations.get(name).tool.annotations?.readOnlyHint === false;
  let response;
  try {
    const { connection_id, ...body } = args;
    const path = '/v1/connections/' + encodeURIComponent(row.connection_id) + '/operations/' + name;
    response = await providers[row.app_id].request(
      env,
      grant.subject,
      path,
      fetcher,
      grant.id,
      body,
      access
    );
    const value = JSON.parse(await readBody(response, 4 * 1024 * 1024, 'application/json'));
    if (!response.ok) {
      const recognized = typeof value?.code === 'string' && knownError(value.code);
      const code = recognized
        ? value.code
        : mutating
          ? 'delivery_unknown'
          : 'temporarily_unavailable';
      // A reason on a write could read as proof that nothing was sent, so only reads carry one.
      // An unrecognized code cannot borrow a diagnosis for the fallback code.
      const reason = !mutating && recognized && knownReason(code, adapterReason(value?.reason)) ? value.reason : undefined;
      return (row.app_id === 'whatsapp' && whatsappRefusal(name, code, value, row)) ||
        failure(code, reason, row.app_id === 'whatsapp' ? whatsappHint(name, code, row, reason) : '');
    }
    // Only the hub can attach a recent-index page after checking both permissions.
    if (row.app_id === 'whatsapp' && ['list_threads', 'whatsapp_list_history_chats'].includes(name) && value && Object.hasOwn(value, 'indexed_page'))
      return failure('temporarily_unavailable', 'invalid_adapter_response');
    if (!matches(value, apps[row.app_id].operations[name].adapterOutput ?? apps[row.app_id].operations[name].tool.outputSchema))
      return mutating ? failure('delivery_unknown') : failure('temporarily_unavailable', 'invalid_adapter_response');
    return row.app_id === 'whatsapp' ? presentWhatsapp(name, value, args, row) : success(value);
  } catch (error) {
    if (mutating) return failure('delivery_unknown');
    const reason = error?.name === 'TimeoutError' ? 'adapter_timeout'
      // A proxy error page or an unreadable error body means the adapter itself did not answer.
      : response?.ok ? 'invalid_adapter_response' : 'adapter_unreachable';
    return failure('temporarily_unavailable', reason);
  }
}
