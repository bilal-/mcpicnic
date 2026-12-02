import { hash, readBody, validConnection } from './common.mjs';
import { apps } from './catalog.mjs';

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
const errorMessages = {
  invalid_input: 'Check the account and tool arguments.',
  access_denied: 'Access to this action is unavailable.',
  provider_request_rejected: 'WhatsApp rejected the query for this target. The reply does not establish your role or whether the request format caused the rejection.',
  provider_forbidden: 'WhatsApp refused this operation for the linked account or target. MCPicnic allowed the tool call. The refusal alone does not identify the cause.',
  not_found: 'The requested item is unavailable.',
  unsupported: 'This action is unavailable.',
  needs_pairing: 'Pair this account again in MCPicnic.',
  temporarily_unavailable: 'The account is temporarily unavailable.',
  conflict: 'This idempotency key was already used for a different action.',
  delivery_unknown: 'WhatsApp may already have carried out the requested action. Reuse the original idempotency key when checking an uncertain result.'
};
export const failure = (code) => ({
  isError: true,
  content: [{ type: 'text', text: JSON.stringify({ code, message: errorMessages[code] }) }]
});
const groupReadReasons = {
  provider_forbidden: {
    invite_permission: 'WhatsApp denied permission to get this invite link. It did not report your group role.',
    not_participating: 'The WhatsApp client reports the linked account is not participating in this group.',
    not_authorized: 'WhatsApp returned 401 for this group query. The response does not identify your role.',
    forbidden: 'WhatsApp returned 403 for this group query. The response does not identify your role.'
  },
  provider_request_rejected: {
    bad_request: 'WhatsApp returned 400 for this group query. The request or target may be unsupported.',
    not_allowed: 'WhatsApp returned 405 for this group query. The operation was not allowed for this target. The response does not identify your role.',
    not_acceptable: 'WhatsApp returned 406 for this group query. The request was rejected as unacceptable.'
  }
};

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

const feedLists = new Map([
  ['whatsapp_list_statuses', 'whatsapp_list_statuses'],
  ['whatsapp_fetch_status_snapshot', 'whatsapp_list_statuses'],
  ['whatsapp_list_calls', 'whatsapp_list_calls'],
  ['whatsapp_fetch_call_snapshot', 'whatsapp_list_calls']
]);

export async function execute(env, grant, row, name, args, fetcher, access) {
  const mutating = row.operations.get(name).tool.annotations?.readOnlyHint === false;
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
      if (row.app_id === 'whatsapp' && ['whatsapp_list_community_members', 'whatsapp_list_join_requests', 'whatsapp_get_group_invite'].includes(name)
          && Object.hasOwn(groupReadReasons, code) && typeof value.provider_reason === 'string'
          && Object.hasOwn(groupReadReasons[code], value.provider_reason)) {
        const reason = value.provider_reason;
        const roleHint = row.operations.has('whatsapp_list_group_members')
          ? ' You can separately check linked_account_role with whatsapp_list_group_members on this same target.'
          : '';
        return { isError: true, content: [{ type: 'text', text: JSON.stringify({code, provider_reason: reason, message: groupReadReasons[code][reason] + roleHint}) }] };
      }
      return failure(code);
    }
    // Only the hub can attach a recent-index page after checking both permissions.
    if (row.app_id === 'whatsapp' && ['list_threads', 'whatsapp_list_history_chats'].includes(name) && value && Object.hasOwn(value, 'indexed_page'))
      return failure('temporarily_unavailable');
    if (!matches(value, apps[row.app_id].operations[name].tool.outputSchema))
      return failure(mutating ? 'delivery_unknown' : 'temporarily_unavailable');
    if (row.app_id === 'whatsapp' && ['list_threads', 'search_messages', 'read_thread'].includes(name) && value.history_coverage === 'partial') {
      const note =
        'MCPicnic indexes new eligible texts after the first chat list, search or thread read. This recent-text index does not import older messages. An empty result describes only the index. Message yourself is always listed, even when it has no indexed texts.';
      const phoneHistory = row.operations.has('whatsapp_search_history')
        ? ' To retrieve older chats from the phone, use whatsapp_list_history_chats and whatsapp_search_history.'
        : ' Retrieving older texts requires the separate Retrieve WhatsApp history permission.';
      const lookupNote = name === 'list_threads' ? ' Chat pages are ordered by stable ID, not by last activity.' : name === 'search_messages' ? ' Queries match message bodies, not contact names.' : '';
    const historyNote = phoneHistory + ' ' + (name === 'list_threads' && !args.cursor ? note + ' ' + whatsappDirectoryNote(row) : note) + lookupNote;
      return success({ ...value, history_note: historyNote });
    }
    if (row.app_id === 'whatsapp' && name === 'whatsapp_list_message_items') {
      if (value.poll_test) {
        const test = value.poll_test;
        const explanations = {
          awaiting: 'The five-minute test is open. Only a handset poll with this exact title and options in this chat can settle it. Awaiting alone gives no reason for a missing poll.',
          excluded_unknown_timer: 'The linked device received the matching test poll. The adapter excluded it because it could not establish the disappearing-message setting.',
          captured: 'The linked device received the matching test poll and the adapter added it to this chat’s rich-item watch.'
        };
          const note = [explanations[test.state]];
        if (test.state === 'excluded_unknown_timer') {
          const match = value.items.find(item => item.outgoing && item.kind === 'poll' &&
            item.text === test.title && item.options?.length === test.options.length &&
            test.options.every((option, i) => item.options[i] === option));
          if (match) {
            note.push('A matching outgoing poll is now in this page of items. Use its message_id to check the poll.');
          } else {
            note.push('Repeating this list cannot restore the discarded live event.');
            if (row.operations.has('whatsapp_request_history_items')) {
              note.push('To look for the original poll, request historical items in this chat, using the message_id of a known later message if available. Then list the items again. The phone decides which earlier messages it returns.');
            } else {
              note.push('Looking for the poll in phone history requires the history and rich-message read permissions for this account.');
            }
          }
          if (value.outgoing_retention === 'eligible_if_non_disappearing') {
            note.push('The adapter now has timer-off evidence for future eligible messages in this chat.');
          }
        }
        return success({ ...value, observation_note: note.join(' ') });
      }
      if (!value.items.length) {
        const note = ['No matching rich items are available in this watch. Text search does not search poll objects.'];
        if (value.outgoing_retention === 'requires_timer_evidence')
          note.push('The disappearing-message setting is unknown for outgoing messages in this chat. This state alone cannot establish whether the linked device received a particular poll.');
        if (value.outgoing_retention === 'excluded_by_timer')
          note.push('The adapter has a disappearing-message timer for this chat and excludes outgoing polls.');
        note.push(row.operations.has('whatsapp_request_history_items')
          ? 'For an earlier poll or attachment, use whatsapp_request_history_items for this chat, then list its items again.'
          : 'Retrieving earlier rich items also requires phone history access for this account.');
        return success({ ...value, observation_note: note.join(' ') });
      }
    }
    const listTool = row.app_id === 'whatsapp' && feedLists.get(name);
    if (listTool) {
      const status = listTool === 'whatsapp_list_statuses';
      const notes = {
        not_requested: 'No historical snapshot request is active for this observation window.',
        requested: 'MCPicnic requested a general WhatsApp history bundle. No matching snapshot has arrived yet. The cause is unknown. Check the existing observation with ' + listTool + '.',
        received: 'A WhatsApp bundle arrived. It can omit ' + (status ? 'Status updates' : 'call records') + '.',
        timed_out: 'The snapshot response window elapsed without a matching bundle. The cause is unknown. Repeating the fetch cannot establish that the account has no records.',
        failed: 'MCPicnic could not complete the request or process a bundle. Earlier records remain unknown.'
      };
      const timing = value.snapshot_state === 'requested' && value.request_started_at && value.response_deadline
        ? ' This attempt started at ' + value.request_started_at + ' and times out at ' + value.response_deadline + '.'
        : '';
      return success({ ...value, snapshot_note: notes[value.snapshot_state] + timing + ' The items are the available observations for this session. Historical coverage is partial.' });
    }
    if (['whatsapp_download_media', 'whatsapp_download_status_media'].includes(name) && value.data_base64) {
      const kind = value.mime_type.split('/')[0];
      const part = ['audio', 'image'].includes(kind)
        ? { type: kind, mimeType: value.mime_type, data: value.data_base64 }
        : { type: 'resource', resource: { uri: 'mcpicnic:attachment/' + encodeURIComponent(args.message_id ?? args.item_id), mimeType: value.mime_type, blob: value.data_base64 } };
      return { structuredContent: value, content: [part] };
    }
    return success(value);
  } catch {
    return failure(mutating ? 'delivery_unknown' : 'temporarily_unavailable');
  }
}
