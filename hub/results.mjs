// MCP tool results for the hub. Error codes map to fixed messages so provider text never reaches the client.
// Provider refusal and delivery wording names WhatsApp, the only registered app; generalize it with the second app.
const errorMessages = {
  invalid_input: 'Check the account and tool arguments.',
  access_denied: 'Access to this action is unavailable.',
  provider_request_rejected: 'WhatsApp rejected the query for this target. The reply does not establish your role or whether the request format caused the rejection.',
  provider_forbidden: 'WhatsApp refused this operation for the linked account or target. MCPicnic allowed the tool call. The refusal alone does not identify the cause.',
  not_found: 'The requested item is unavailable.',
  wrong_item_kind: 'This item is a different kind than this tool needs, for example not a poll, not an event, or without an attachment.',
  unsupported: 'This action is unavailable.',
  needs_pairing: 'Pair this account again in MCPicnic.',
  temporarily_unavailable: 'The account is temporarily unavailable.',
  conflict: 'This idempotency key was already used for a different action.',
  delivery_unknown: 'WhatsApp may already have carried out the requested action. Reuse the original idempotency key when checking an uncertain result.'
};
// Content-free causes the adapter or hub can attach to an error. Each one adds
// a fixed sentence; reasons outside this list are dropped.
const reasonMessages = {
  temporarily_unavailable: {
    account_offline: 'The linked device is not connected to WhatsApp right now. Check that the phone is online, then retry.',
    history_session_ended: 'The phone history session for this authorization ended during this call. Parallel calls share one session and do not replace it. Repeat the request without the old cursor to start a new session.',
    history_busy: 'Too many phone history requests are open on this account. Wait a few minutes for them to finish, then retry.',
    phone_request_failed: 'WhatsApp did not accept the request to the phone. Retry later.',
    media_download_failed: 'Downloading the attachment from WhatsApp failed. Retry later; the file may still be available.',
    media_size_mismatch: 'The downloaded attachment did not match its declared size, so it was discarded. Retry later.',
    adapter_timeout: 'The WhatsApp service did not answer within 25 seconds. Retry the request.',
    adapter_unreachable: 'MCPicnic could not reach the WhatsApp service. Retry later.',
    invalid_adapter_response: 'The WhatsApp service returned a response MCPicnic could not check, so it was withheld. Retry the request.',
    upstream_unreachable: 'MCPicnic could not reach the other app\u2019s MCP server. Retry later.',
    upstream_timeout: 'The other app\u2019s MCP server did not answer in time. Retry the request.',
    upstream_error: 'The other app\u2019s MCP server returned an error for this call. Retry later.',
    invalid_upstream_response: 'The other app\u2019s MCP server returned a response MCPicnic could not read, so it was withheld. Retry the request.'
  },
  access_denied: {
    upstream_sign_in_required: 'The other app no longer accepts this account\u2019s sign-in. Link the account again in MCPicnic.',
    upstream_tool_changed: 'The other app changed this tool since the account was approved. Approve the account again in MCPicnic before using it.'
  },
  invalid_input: {
    invalid_cursor: 'The cursor is not valid here. A cursor works only with the tool, account and arguments that returned it, and history cursors end with their ten-minute session. Repeat the request without the cursor.'
  },
  not_found: {
    media_expired: 'WhatsApp no longer serves this attachment. The message may remain visible on the phone.',
    media_unavailable: 'WhatsApp did not return a usable copy of this attachment, so retrying is unlikely to help. Open it on the phone.'
  },
  unsupported: {
    attachment_too_large: 'The attachment exceeds the 1 MiB inline limit. Open it on the phone.',
    upstream_result_too_large: 'The result exceeds the 1 MiB relay limit. Narrow the request, for example with a smaller page size.'
  }
};
// Only the hub can observe its own connection to an adapter.
const hubReasons = new Set(['adapter_timeout', 'adapter_unreachable', 'invalid_adapter_response',
  'upstream_unreachable', 'upstream_timeout', 'upstream_error', 'invalid_upstream_response',
  'upstream_sign_in_required', 'upstream_tool_changed', 'upstream_result_too_large']);
export const adapterReason = (reason) => (hubReasons.has(reason) ? undefined : reason);
export const knownError = (code) => Object.hasOwn(errorMessages, code);
export const knownReason = (code, reason) =>
  typeof reason === 'string' && Object.hasOwn(reasonMessages, code) && Object.hasOwn(reasonMessages[code], reason);
export const failure = (code, reason, hint = '') => ({
  isError: true,
  content: [{ type: 'text', text: JSON.stringify(knownReason(code, reason)
    ? { code, reason, message: errorMessages[code] + ' ' + reasonMessages[code][reason] + hint }
    : { code, message: errorMessages[code] + hint }) }]
});
export const success = (data) => ({
  structuredContent: data,
  content: [{ type: 'text', text: JSON.stringify(data) }]
});
