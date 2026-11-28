# Adapter protocol, draft 1

This contract defines what an adapter must do regardless of its implementation language. The hub exposes MCP to assistants and calls inbox adapters internally. The draft leaves the internal process transport open. A Rust implementation and a Go implementation must produce the same observable behavior.

## Registration and compatibility

Validate each manifest against [manifest.schema.json](manifest.schema.json) before loading it. An inbox declares its pairing methods and operations. An assistant declares its transport, setup documentation, and the operations it can expose. The hub rejects duplicate adapter IDs and unsupported contract versions. Packaging, release versions, and the negotiated MCP protocol version are independent of this contract version. The two example manifests are design targets.

Registrations are operator-controlled. A manifest is descriptive metadata. Installing an adapter that handles credentials requires an explicit operator decision. Granting an assistant access cannot install code.

## Identity and capabilities

A **connection** is one user's paired inbox account. A **grant** binds one user's assistant authorization to permissions on one or more of that user's connections. Two logins to the same assistant product may have separate grants. If the assistant vendor shares one authorization across multiple bots, the UI must describe that account-level scope.

| Tool name | Permission | Behavior |
| --- | --- | --- |
| list_inboxes | Any current permission on a connection | Return only granted, supported connections and their effective permissions. The hub implements this tool. |
| search_messages | Read | Search the available history for one inbox. Return matches with opaque message and conversation IDs. |
| read_thread | Read | Return a page of messages for one conversation in one inbox. |
| send_message | Write | Send one text message to a known conversation. Require a caller-provided idempotency key. |

For each call, intersect the user's grant with both adapters' supported operations. Derive the user and grant from validated authorization. Resolve every connection, conversation, message, and cursor within that scope. Reject a foreign ID without revealing whether it exists. A write-only grant can send to an already known conversation ID, but cannot enumerate threads or search for recipients. Sending grants no deletion rights. Adding a future delete tool never expands existing grants.

## Inbox adapter

| Hub call | Adapter obligation |
| --- | --- |
| begin_pairing | Start a short-lived pairing attempt bound to the signed-in user and chosen adapter. Return an opaque attempt ID, expiry, and a challenge matching the declared pairing method. Only the owner's setup UI can retrieve the challenge. |
| pairing_status | Report pending, paired, expired, cancelled, or failed for that attempt. Repeated successful checks resolve to the same connection. Expired or cancelled attempts cannot complete. |
| cancel_pairing | Invalidate the challenge and discard temporary credentials. Repeated cancellation is safe. |
| connection_status | Report ready, temporarily offline, or needs pairing. A restart restores a valid persisted session without creating a second connection. |
| execute | Accept a hub-authorized operation and connection-scoped data. Return the normalized output or a typed error. Keep provider-specific IDs, credentials, and retry logic inside the adapter boundary. |
| disconnect | Immediately block new operations for this connection in the hub. Invalidate its grants, stop syncing, remove local credentials and cached messages, and attempt provider unlink. If remote unlink fails, expose phone-side unlink instructions and keep the local connection disabled. |

The [pairing status schema](pairing.schema.json) defines what begin_pairing and pairing_status return. Treat the QR payload as a short-lived secret and render it only for the owner. The attempt moves from pending to one terminal state. A refreshed challenge may replace an earlier one within the same pending attempt.

Pairing sessions and messaging credentials belong to the connector. An assistant never receives a pairing challenge, browser session credential, or provider token. The hub must resolve concurrent pairing, disconnect, and restart consistently. A stale callback cannot resurrect an unlinked connection.

## Assistant adapter

A remote MCP assistant uses Streamable HTTP at the hub's MCP endpoint. Use standard initialization, version and capability negotiation, OAuth discovery, resource-specific access tokens, and MCP tool discovery and invocation. The server validates the token's intended audience. The authorization screen identifies the assistant, inboxes, and requested permissions. A copied endpoint URL conveys no authority. [MCP specification](https://modelcontextprotocol.io/specification/latest) · [MCP authorization](https://modelcontextprotocol.io/specification/latest/basic/authorization)

Each assistant integration supplies a setup guide and an end-to-end check in that actual client. An assistant plugin may wrap the remote server if the vendor requires packaging. Any future transport must invoke the same hub authorization and execution path. The adapter cannot grant itself an inbox or an operation.

On tools/list, expose an operation only if it is available on at least one granted connection. On tools/call, recheck the specific connection and the live grant, even for a tool already returned by discovery. After revocation, deny all new calls through that grant immediately. A message already handed to a provider may still be delivered. Report that outcome honestly.

## Message exchange

[tools.schema.json](tools.schema.json) defines the input and successful output types by tool name. Use these definitions for MCP tool schemas. Return machine-readable successful results in structuredContent with a matching textual representation for clients that use content. Missing or invalid authorization uses the MCP HTTP authorization flow. Malformed JSON-RPC uses protocol errors. Tool execution errors set isError and use the ErrorResult shape in content. Clients may branch on its stable code.

Search results are newest first. Thread pages are oldest first. Use a stable ID as the tie-breaker for equal timestamps. A cursor is opaque and bound to the caller, connection, operation, and query. The final page omits its cursor. An empty page is a successful result. History coverage describes the local archive for this connection. Return partial or unknown whenever completeness cannot be established.

Persist each send key in the scope of its user, grant, and connection before dispatch. Bind it to the exact destination and message using a keyed fingerprint. Concurrent retries with identical input must not dispatch twice. Different input with the same key returns conflict. Keep the result or pending record for at least 24 hours. Clients must not automatically retry outside that window. After a timeout or crash where provider acceptance is uncertain, return delivery_unknown and retain the pending key. Do not send again unless the provider can establish that the first attempt was never accepted. Accepted means the provider acknowledged the send. It makes no claim about delivery or read receipts.

## Privacy, retirement, and acceptance

The hub and plugins collect no product telemetry. Do not record tool-call histories, message searches, analytics events, crash uploads, or third-party tracking. Persist only state necessary to provide the service, such as grants, paired sessions, a search index, and bounded send-deduplication records. Keep message contents and credentials out of logs. Disclose hosting and assistant providers' independent data handling before real users connect.

When an official connector arrives, compare the account type, operations, and assistants it serves. Mark the superseded adapter deprecated, stop new pairings when a replacement is usable, and let users authorize and test the replacement. Existing grants and secrets never transfer implicitly. Retire the old connection after explicit cutover and cleanup.

Before an implementation is called compatible, exercise these cases with synthetic accounts:

1. Pair two users whose inboxes contain a conversation with the same name. Cross-user search, thread IDs, send destinations, and replayed cursors cannot cross the boundary.
2. Grant Read for one assistant and Write for another. A read-only send and a write-only search must each fail even when called directly.
3. Submit two concurrent sends with one key. Observe one provider dispatch. Simulate a crash after dispatch and verify the retry reports uncertainty or the original result.
4. Revoke one assistant, then repeat a previously successful call. It must fail while another authorized assistant still works.
5. Restart the adapter, page through partial history, then unlink during reconnect. Confirm the session resumes once after restart and stays disconnected after unlink.
6. Inspect network traffic and persisted data during pairing, reads, sends, and failures. Verify no telemetry is emitted and that failed calls leave no search or message content in logs.
