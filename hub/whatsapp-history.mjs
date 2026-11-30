import { failure, success } from './adapters.mjs';

// WhatsApp's provider cursors consist of base64url segments and never contain a colon.
const phonePrefix = 'phone:';
export const phoneReads = new Map([
  ['list_threads', 'whatsapp_list_history_chats'],
  ['search_messages', 'whatsapp_search_history'],
  ['read_thread', 'whatsapp_read_history']
]);

const coverageNotes = {
  pending: 'The phone history request is pending. Retry this same tool later with cursor "phone:". An empty page does not establish that the chat or message is absent.',
  timed_out: 'The phone history request timed out. Historical coverage is unknown. Retry this same tool later with cursor "phone:".',
  failed: 'The phone history request failed. Historical coverage is unknown. Retry this same tool later with cursor "phone:".',
  received: 'Includes the available phone snapshot. WhatsApp can return only part of the account history.'
};

// Preserve the shape and arguments of the original MCP tools for clients with cached tool lists.
export async function readWithHistory(name, args, callRecent, callPhone) {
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
          history_note: 'This page contains recent indexed results. Continue with next_cursor, or use cursor "phone:" on this same tool to go straight to earlier phone history.' });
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
  return success({
    [key]: [...rows, ...page[key].filter(item => !seen.has(item[id]))],
    history_coverage: 'partial',
    history_note: coverageNotes[page.sync_state] + (phonePage ? ' Phone history can overlap earlier indexed pages. Use item IDs when counting results.' : ''),
    ...(page.next_cursor && { next_cursor: phonePrefix + page.next_cursor })
  });
}
