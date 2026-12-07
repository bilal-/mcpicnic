import { apps } from './catalog.mjs';
import { success } from './results.mjs';

// WhatsApp-specific hub rules: directory handle permissions and the guidance added to adapter results.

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

// Directory handles carry a distinct namespace; canonical conversation IDs have no dot.
const handleCapabilities = { wdg: 'whatsapp.groups_read', wdc: 'whatsapp.contacts_read', wdm: 'whatsapp.communities_read' };
// Community parents cannot be message or thread destinations.
const destinations = new Set(['wdg', 'wdc']);
export const handleCapability = (id) => handleCapabilities[id.split('.')[0]];
// Member IDs (wam.) come from these lists. The adapter seals the issuing
// list's permission into each ID and requires the grant to still hold it.
const memberSources = ['whatsapp.members_read', 'whatsapp.community_members_read', 'whatsapp.join_requests_read', 'whatsapp.blocks_read'];
// The directory and member-list permissions this grant still holds. The
// adapter checks them again for IDs passed as an account action's target or member.
export const targetCapabilities = (permissions) =>
  [...new Set(Object.values(handleCapabilities)), ...memberSources].filter((id) => permissions.includes(id));
// Refuse a directory or member ID early when the grant holds no permission that
// could unlock it. The adapter makes the exact check for member IDs.
export function handleRefused(id, permissions) {
  if (typeof id !== 'string') return false;
  if (id.startsWith('wam.')) return !memberSources.some((p) => permissions.includes(p));
  const cap = handleCapability(id);
  return Boolean(cap) && !permissions.includes(cap);
}
export function directoryAccess(appId, conversationId, permissions) {
  if (appId !== 'whatsapp' || typeof conversationId !== 'string' || !conversationId.includes('.')) return {};
  const namespace = conversationId.split('.', 1)[0];
  const capability = destinations.has(namespace) && handleCapabilities[namespace];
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

// A wrong_item_kind error points to the list that shows item kinds, when this account can use it.
// A not_found from a rich-item read usually means the message is outside the
// current watch, so it points to the history request when this account has it.
export function whatsappHint(name, code, row, reason) {
  if (code === 'not_found' && !reason && ['whatsapp_download_media', 'whatsapp_poll_results'].includes(name))
    return row.operations.has('whatsapp_request_history_items')
      ? ' If the message is older than the current item watch, use whatsapp_request_history_items for this chat, then list its items again.'
      : '';
  if (code !== 'wrong_item_kind') return '';
  const list = name === 'whatsapp_download_status_media' ? 'whatsapp_list_statuses' : 'whatsapp_list_message_items';
  return row.operations.has(list) ? ' Use ' + list + ' on this account to find an item of the right kind.' : '';
}

// A bounded provider reason on a group read becomes a fixed explanation. Other refusals use the generic code.
export function whatsappRefusal(name, code, value, row) {
  if (['whatsapp_list_community_members', 'whatsapp_list_join_requests', 'whatsapp_get_group_invite'].includes(name)
      && Object.hasOwn(groupReadReasons, code) && typeof value.provider_reason === 'string'
      && Object.hasOwn(groupReadReasons[code], value.provider_reason)) {
    const reason = value.provider_reason;
    const roleHint = row.operations.has('whatsapp_list_group_members')
      ? ' You can separately check linked_account_role with whatsapp_list_group_members on this same target.'
      : '';
    return { isError: true, content: [{ type: 'text', text: JSON.stringify({code, provider_reason: reason, message: groupReadReasons[code][reason] + roleHint}) }] };
  }
}

// Add coverage guidance to a validated WhatsApp result and return media as MCP content parts.
export function presentWhatsapp(name, value, args, row) {
  if (['list_threads', 'search_messages', 'read_thread'].includes(name) && value.history_coverage === 'partial') {
    const note =
      'MCPicnic indexes new eligible texts after the first chat list, search or thread read. This recent-text index does not import older messages. An empty result describes only the index. Message yourself is always listed, even when it has no indexed texts.';
    const phoneHistory = row.operations.has('whatsapp_search_history')
      ? ' To retrieve older chats from the phone, use whatsapp_list_history_chats and whatsapp_search_history.'
      : ' Retrieving older texts requires the separate Retrieve WhatsApp history permission.';
    const lookupNote = name === 'list_threads' ? ' Chat pages are ordered by stable ID, not by last activity.' : name === 'search_messages' ? ' Queries match message bodies, not contact names.' : '';
    const historyNote = phoneHistory + ' ' + (name === 'list_threads' && !args.cursor ? note + ' ' + whatsappDirectoryNote(row) : note) + lookupNote;
    return success({ ...value, history_note: historyNote });
  }
  if (name === 'whatsapp_list_message_items') {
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
  if (name === 'whatsapp_history_details') {
    // Only the hub writes this note.
    const { observation_note, ...rest } = value;
    const notes = [];
    if (!args.conversation_id) notes.push({
      pending: 'The phone has not answered the account-wide request yet, so this list is incomplete. Ask again in a few seconds.',
      timed_out: 'The phone did not answer the account-wide request in time, so these are only chats seen in other replies this session. Request a specific conversation_id for its details.',
      failed: 'The account-wide request to the phone failed, so these are only chats seen in other replies this session. Request a specific conversation_id for its details.'
    }[rest.sync_state] ?? 'This lists the chats in the phone replies received during this ten-minute session, not every chat on the account.');
    if (rest.target_observed === false)
      notes.push(args.message_id
        ? 'No matching message appeared in the available phone metadata. Its receipts, reactions, star and pin remain unknown; this does not show that none exist.'
        : 'No metadata for this chat appeared in the available phone reply. Its settings and message details remain unknown. The phone can include the chat in a later reply, so repeating the request shortly may help.');
    // The phone can key a direct chat by its other WhatsApp address. A directory
    // ID (wdg., wdc.) is always answered with chat IDs, so only chat IDs compare.
    if (args.conversation_id && !args.conversation_id.includes('.') &&
        [...rest.chats, ...rest.messages].some(item => item.conversation_id !== args.conversation_id))
      notes.push('WhatsApp reported this chat under its other address, so the conversation and message IDs here differ from the ones requested. They refer to the same chat and messages, and both forms work with the history tools.');
    return success(notes.length ? { ...rest, observation_note: notes.join(' ') } : rest);
  }
  const listTool = feedLists.get(name);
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
    const { data_base64, ...file } = value;
    return { structuredContent: file, content: [part, { type: 'text', text: JSON.stringify(file) }] };
  }
  return success(value);
}
