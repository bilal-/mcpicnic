// MCP tool results for the hub. Error codes map to fixed messages so provider text never reaches the client.
// Provider refusal and delivery wording names WhatsApp, the only registered app; generalize it with the second app.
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
export const knownError = (code) => Object.hasOwn(errorMessages, code);
export const failure = (code) => ({
  isError: true,
  content: [{ type: 'text', text: JSON.stringify({ code, message: errorMessages[code] }) }]
});
export const success = (data) => ({
  structuredContent: data,
  content: [{ type: 'text', text: JSON.stringify(data) }]
});
