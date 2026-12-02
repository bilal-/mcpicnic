import { failure, success } from './adapters.mjs';

// WhatsApp's provider cursors consist of base64url segments and never contain a colon.
const phonePrefix = 'phone:';
export const phoneReads = new Map([
  ['list_threads', 'whatsapp_list_history_chats'],
  ['search_messages', 'whatsapp_search_history'],
  ['read_thread', 'whatsapp_read_history']
]);

const coverageNotes = {
  not_requested: 'No phone history request was sent for this chat-only lookup.',
  pending: 'MCPicnic is waiting for usable history. The cause is unknown. An empty pending page does not establish that a chat or message is absent.',
  timed_out: 'The request window expired without usable history. Historical coverage is unknown. A timeout cannot tell whether the phone was offline or a reply could not be matched. Avoid repeating the same account-wide request.',
  failed: 'MCPicnic could not complete the history request or process its reply. Historical coverage is unknown.',
  received: 'Includes available phone history. WhatsApp can return only part of the account history.'
};

export async function listJoinedGroupThreads(args, callDirectory) {
  const { cursor, ...directoryArgs } = args;
  const next = cursor.slice('groups:'.length);
  if (next) directoryArgs.cursor = next;
  const result = await callDirectory(directoryArgs);
  if (result.isError) return result;
  const page = result.structuredContent;
  return success({
    threads: page.items.map(item => ({ conversation_id: item.id, label: item.label })),
    history_coverage: 'partial',
    history_note: 'These names come from the joined-group directory. Membership alone does not establish which messages are available.',
    ...(page.next_cursor && { next_cursor: 'groups:' + page.next_cursor })
  });
}

// Preserve the shape and arguments of the original MCP tools for clients with cached tool lists.
export async function readWithHistory(name, args, callRecent, callPhone, groupsAllowed) {
  const phonePage = args.cursor?.startsWith(phonePrefix);
  const key = name === 'list_threads' ? 'threads' : 'messages';
  const limit = args.limit ?? 25;
  let rows = [];
  if (!phonePage) {
    const recent = await callRecent();
    if (recent.isError) {
      // A chat discovered on the phone may never have appeared in the local text index.
      if (name !== 'read_thread' || args.cursor || JSON.parse(recent.content[0].text).code !== 'not_found')
        return recent;
    } else {
      const page = recent.structuredContent;
      rows = page[key];
      if (page.next_cursor || rows.length >= limit) {
        return success({ ...page, next_cursor: page.next_cursor ?? phonePrefix,
          history_note: (name === 'list_threads' ? 'Chats are ordered by stable ID, not by last activity. ' : '') + 'This page contains recent indexed results. Continue with next_cursor, or use cursor "phone:" on this same tool to go straight to earlier phone history.' });
      }
    }
  }
  const { cursor, ...phoneArgs } = args;
  if (phonePage && cursor.length > phonePrefix.length) phoneArgs.cursor = cursor.slice(phonePrefix.length);
  phoneArgs.limit = limit - rows.length;
  const history = await callPhone(phoneArgs);
  if (history.isError) {
    if (phonePage || !rows.length || JSON.parse(history.content[0].text).code === 'access_denied')
      return history;
    return success({
      [key]: rows,
      history_coverage: 'partial',
      history_note: 'Only recent indexed results are available. The phone history lookup did not succeed. Historical coverage is unknown. Retry this tool later with cursor "phone:".'
    });
  }
  const page = history.structuredContent;
  const id = name === 'list_threads' ? 'conversation_id' : 'message_id';
  const seen = new Set(rows.map(item => item[id]));
  const guidance = [];
  if (name === 'list_threads') guidance.push('Chat pages use stable IDs for ordering and cover only available chats. A page size is not a recency ranking.');
  if (name === 'search_messages') guidance.push('A search matches message text. Contact names are looked up separately.');
  if (name === 'read_thread' && !rows.length && !page.messages.length)
    guidance.push('No messages were returned for this chat. This does not establish its history on the phone, whether the phone is offline, or that the conversation took place in a group.');
  if (page.provider_history_status === 'more_on_phone') guidance.push('WhatsApp reports that this conversation has more history on the phone.');
  if (page.provider_history_status === 'no_more_on_phone') guidance.push('WhatsApp reports that it reached the end of the available phone history for this conversation.');
  if (page.provider_history_status === 'more_on_phone_access_denied') guidance.push('WhatsApp reports that more messages exist on the phone but this linked device cannot access them.');
  if (page.pairing_chat_status === 'no_saved_chat') guidance.push('No entry matched this contact in the saved pairing catalogue.');
  if (page.pairing_chat_status === 'no_saved_chat_after_direct_reset') guidance.push('No entry matched this contact in the saved pairing catalogue. MCPicnic previously cleared direct-chat entries as a privacy precaution. The original transfer contents are unknown.');
  if (page.request_scope === 'chat') {
    guidance.push(page.anchor_status === 'not_required'
      ? 'MCPicnic requested history for this specific WhatsApp contact without a prior message.'
      : 'MCPicnic requested earlier messages in this specific chat.');
  }
  if (page.request_scope === 'account') guidance.push(name === 'read_thread'
    ? 'This lookup used the account-wide snapshot. No chat-specific request is shown for this conversation.'
    : 'This lookup used the account-wide snapshot.');
  if (page.request_scope === 'none' && page.history_source !== 'pairing_import') guidance.push('No phone request is associated with this result.');
  if (page.send_status === 'acknowledged' && page.sync_state !== 'received') guidance.push('WhatsApp acknowledged the request at its server. This acknowledgement does not confirm a reply from the phone.');
  if (name === 'read_thread' && page.anchor_status === 'unavailable')
    guidance.push('MCPicnic looked for an eligible WhatsApp message in this chat to start an earlier-history request and found none. Knowing the contact or group ID alone is insufficient.');
  if (page.send_status === 'unconfirmed') guidance.push('MCPicnic could not confirm that WhatsApp accepted the request.');
  if (page.send_status === 'sending') guidance.push('The adapter is still submitting the request.');

  if (page.sync_state !== 'received' && name === 'list_threads') {
    guidance.push('If recent messages have arrived in a known chat, use read_thread on that conversation with cursor "phone:" to request earlier messages for that chat.');
    if (groupsAllowed) guidance.push('To see joined group names now, use list_threads with cursor "groups:". Report them as group memberships.');
  }
  if (phonePage) guidance.push('Phone history can overlap earlier indexed pages. Use item IDs when counting results.');
  return success({
    [key]: [...rows, ...page[key].filter(item => !seen.has(item[id]))],
    history_coverage: 'partial',
    history_note: [page.history_source === 'pairing_import'
      ? "These historical results came from this account’s saved pairing history. This page did not request a fresh phone snapshot. Follow next_cursor to continue. Coverage is partial."
      : coverageNotes[page.sync_state], ...guidance].join(' '),
    ...(page.next_cursor && { next_cursor: phonePrefix + page.next_cursor })
  });
}
