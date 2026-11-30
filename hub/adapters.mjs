import { hash, readBody, validConnection } from './common.mjs';
import { apps } from './catalog.mjs';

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
  if (access.matchIndexedPins) headers['X-MCPicnic-Message-Read'] = '1';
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
const errorMessages = {
  invalid_input: 'Check the account and tool arguments.',
  access_denied: 'Access to this action is unavailable.',
  not_found: 'The requested item is unavailable.',
  unsupported: 'This action is unavailable.',
  needs_pairing: 'Pair this account again in MCPicnic.',
  temporarily_unavailable: 'The account is temporarily unavailable.',
  conflict: 'This idempotency key was already used for different message details.',
  delivery_unknown: 'The message may already have been sent. Do not resend it with a new key.'
};
export const failure = (code) => ({
  isError: true,
  content: [{ type: 'text', text: JSON.stringify({ code, message: errorMessages[code] }) }]
});
export const success = (data) => ({
  structuredContent: data,
  content: [{ type: 'text', text: JSON.stringify(data) }]
});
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
    case 'integer':
      return (
        Number.isSafeInteger(value) &&
        value >= (schema.minimum ?? -Infinity) &&
        value <= (schema.maximum ?? Infinity)
      );
    case 'string': {
      if (typeof value !== 'string') return false;
      const length = Array.from(value).length;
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
// Directory handles carry a distinct namespace; canonical conversation IDs have no dot.
export function directoryAccess(appId, conversationId, permissions) {
  if (appId !== 'whatsapp' || typeof conversationId !== 'string' || !conversationId.includes('.')) return {};
  const namespace = conversationId.split('.', 1)[0];
  const capability = { wdg: 'whatsapp.groups_read', wdc: 'whatsapp.contacts_read' }[namespace];
  if (typeof capability !== 'string' || !permissions.includes(capability)) return { denied: true };
  return { capability };
}

function whatsappDirectoryNote(row) {
  const available = [];
  const missing = [];
  const app = apps.whatsapp;
  for (const name of ['whatsapp_list_groups', 'whatsapp_list_communities', 'whatsapp_list_contacts']) {
    if (row.operations.has(name)) {
      available.push(name);
    } else {
      const permission = app.operations[name].required[0];
      missing.push(app.capabilities.find((capability) => capability.id === permission).label);
    }
  }
  return [
    'Groups, communities and contacts have separate directories. This chat list does not establish which entries those directories contain.',
    available.length && 'For relevant requests, use the authorized tools on this account: ' + available.join(', ') + '.',
    missing.length && 'Directory permissions missing from this authorization: ' + missing.join(', ') + '. To add any of these, review assistant access and reconnect with the desired permissions. The phone pairing can stay in place.'
  ].filter(Boolean).join(' ');
}

export async function execute(env, grant, row, name, args, fetcher, access) {
  const mutating = name === 'send_message';
  try {
    const { connection_id, ...body } = args;
    const path = '/v1/connections/' + encodeURIComponent(row.connection_id) + '/operations/' + name;
    const response = await providers[row.app_id].request(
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
      const code = Object.hasOwn(errorMessages, value?.code ?? '')
        ? value.code
        : mutating
          ? 'delivery_unknown'
          : 'temporarily_unavailable';
      return failure(code);
    }
    if (!matches(value, apps[row.app_id].operations[name].tool.outputSchema))
      return failure(mutating ? 'delivery_unknown' : 'temporarily_unavailable');
    if (row.app_id === 'whatsapp' && value.history_coverage === 'partial') {
      const note =
        'MCPicnic indexes new eligible texts after the first chat list, search or thread read. Earlier WhatsApp history is never imported. An empty result describes only the index. Message yourself is always listed, even when it has no indexed texts.';
      const historyNote = name === 'list_threads' && !args.cursor ? note + ' ' + whatsappDirectoryNote(row) : note;
      return success({ ...value, history_note: historyNote });
    }
    return success(value);
  } catch {
    return failure(mutating ? 'delivery_unknown' : 'temporarily_unavailable');
  }
}
