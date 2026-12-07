# Adapter protocol, draft 2

This contract defines what an adapter must do regardless of its implementation language. The hub exposes MCP to assistants and routes operations to app adapters. WhatsApp is the current messaging adapter. The draft leaves the internal process transport open. A Rust implementation and a Go implementation must produce the same observable behavior.

## Registration and compatibility

Validate each manifest against [manifest.schema.json](manifest.schema.json) before loading it. An inbox declares its pairing methods, capability catalog, and the capabilities each operation requires. An assistant declares its transport, setup documentation, and the operations it can expose. A loader must reject duplicate adapter IDs and unsupported contract versions. The current hub uses an operator-reviewed static registry. Its manifest and capability checks run with `uv run contracts/check.py`. Packaging, release versions, and the negotiated MCP protocol version are independent of this contract version. Draft 2 changes the inbox manifest and permission identifiers. Reject unsupported versions explicitly. Any experimental grants that used its bare `read` or `write` values require fresh consent to the corresponding draft 2 capabilities.

Registrations are operator-controlled. A manifest is descriptive metadata. Installing an adapter that handles credentials requires an explicit operator decision. Granting an assistant access cannot install code.

## App connections and assistant access

An app adapter manages accounts for one product. Use manifest kind `app` for new products. Draft 2 also accepts `inbox` for existing messaging adapters. A connection belongs to one member and one app adapter. An assistant authorization can cover several connections, and several authorizations can use the same connection. Revoking an assistant authorization preserves the app pairing. Unlinking an app connection ends access from every assistant to that connection. `list_inboxes` discovers messaging connections in the WhatsApp pilot. Future app types can register their own operations.

An app may declare `coverage` in its manifest. Each feature has an app-local ID, a label, a `supported`, `partial` or `unavailable` status, a description of its scope, and references to registered operations. An unavailable feature has no operations. Assistants can request this catalog with `list_inboxes({ "include_coverage": true })`. Each visible account reports the connector's documented coverage and the subset of each feature's operations that the current assistant can call on that account. Coverage never grants access or asserts that a member has any contacts, chats or messages. Without the flag, discovery retains its original response shape. An app that omits coverage makes no coverage claim.

## Identity and capabilities

A **connection** is one member’s linked account on one app. A **grant** binds one user's assistant authorization to permissions on one or more of that user's connections. Two logins to the same assistant product may have separate grants. If the assistant vendor shares one authorization across multiple bots, the UI must describe that account-level scope. The owner can edit a shared account’s permissions in place. The next MCP request reads the saved permissions on the same authorization. Clearing the selection hides that account from discovery until the owner restores access. Other accounts and grants keep their own selections.

### Capability registration

A capability is one named authority over one connection. Its **ID** is stable, case-sensitive, and namespaced. Its **label and description** tell the user what granting it allows. The consent UI renders those strings, while grants and server checks use exact IDs. Dots delimit the namespace and action. They imply no inheritance. Wildcards, prefixes, and localized display labels are invalid grant entries.

The hub reserves the `messaging` namespace. Draft 2 defines `messaging.read` for searching and reading messages and `messaging.send` for sending messages. An operator-installed adapter may register capabilities under its own adapter ID, such as `whatsapp.react`. Other shared namespaces require an explicit hub definition. Registration must reject undefined references, an unowned namespace, a redefinition of a reserved operation, or an extension tool name that conflicts with a different installed operation. Every executable operation needs a registered handler, input and result schemas, and a nonempty capability requirement. JSON Schema verifies manifest shape. The hub must also perform these registry checks before enabling an adapter.

The inbox manifest maps each tool name to **all** the capability IDs required to run it. Shared tools must at least require the canonical IDs below. The assistant manifest lists tool names its integration can expose. Listing a tool conveys no authority. A product may add tools and capabilities without changing the manifest schema.

| Shared messaging and discovery tools | Required authority on the target connection | Behavior |
| --- | --- | --- |
| list_inboxes | At least one currently authorized and usable operation | The hub returns visible connections and their effective capability IDs. This discovery tool is reserved to the hub. |
| list_threads | `messaging.read` | List available conversations for one messaging account. The WhatsApp recent index includes its self-chat on the first page. |
| search_messages | `messaging.read` | Search the available history for one inbox. Return matches with opaque message and conversation IDs. |
| read_thread | `messaging.read` | Return a page of messages for one conversation in one inbox. |
| send_message | `messaging.send` | Send one text message to a known conversation. Require a caller-provided idempotency key. |

The installed WhatsApp adapter requires `messaging.read`, `messaging.send` and `whatsapp.react` to set or remove a reaction. A future calendar adapter could define `calendar.cancel_event` for event cancellation. Each operation declares the exact permissions required on the selected connection.

### Consent, enforcement, and upgrades

Store the exact approved capability IDs for each grant and connection. If the UI offers a preset such as “Read and send,” expand it to a displayed list at consent and persist that selection. Re-evaluating an old preset after an upgrade would silently broaden access. New capabilities start ungranted. Reserve a new ID and request consent before broadening the meaning of an existing capability, including making a new side effect reachable under it. Keep retired IDs reserved. Disable their operations immediately and clear affected grants. Re-enabling retired authority requires fresh consent.

For every call, derive the user and grant from validated authorization. Resolve the connection and operation on the server, confirm that both adapters support that operation, and check every required ID against the live exact grant for that connection. Reject any unregistered capability or operation, missing required grant, or disabled handler. Check nested IDs and cursors within the same connection. A foreign ID must not reveal whether it exists. The `permissions` field returned by `list_inboxes` contains only the granted IDs used by that assistant's currently executable operations. A send-only grant can send to an already known conversation ID. It cannot search for recipients or delete messages.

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

A connector can offer an owner a storage choice before pairing when registration determines what data the provider will deliver. Record that choice per connection. An omitted option must preserve the previous default. Assistant authorization is independent. Apply the current grant to each operation on saved data and offer the owner a way to erase that import while staying connected.

Pairing sessions and messaging credentials belong to the connector. An assistant never receives a pairing challenge, browser session credential, or provider token. The hub must resolve concurrent pairing, disconnect, and restart consistently. A stale callback cannot resurrect an unlinked connection.

## Assistant adapter

A remote MCP assistant uses Streamable HTTP at the hub's MCP endpoint. Use standard initialization, version and capability negotiation, OAuth discovery, resource-specific access tokens, and MCP tool discovery and invocation. The server validates the token's intended audience. The authorization screen identifies the assistant, inboxes, and requested permissions. A copied endpoint URL conveys no authority. [MCP specification](https://modelcontextprotocol.io/specification/latest) · [MCP authorization](https://modelcontextprotocol.io/specification/latest/basic/authorization)

Each assistant integration supplies a setup guide and an end-to-end check in that actual client. An assistant plugin may wrap the remote server if the vendor requires packaging. Any future transport must invoke the same hub authorization and execution path. The adapter cannot grant itself an inbox or an operation.

`tools/list` returns each tool once if at least one connection in the grant can use it. With no usable connections the list is empty. To answer “Can I do this on this account?”, call `list_inboxes` with `{"include_coverage":true}`, match the returned `connection_id`, and read the feature’s `support`, `operations` and `allowed_operations`. For example, a member could permit attachment downloads on one WhatsApp number and only text reads on a second number. Both accounts share a single MCP endpoint. Treat connection IDs as opaque and use the chosen account’s ID for each call.

On `tools/call`, recheck the specific connection and the live grant, even for a tool already returned by discovery. After revocation, deny all new calls through that grant immediately. A message already handed to a provider may still be delivered. Report that outcome honestly.

## Message exchange

[tools.schema.json](tools.schema.json) defines the input and successful output types by tool name. Use these definitions for MCP tool schemas. The hub returns successful JSON results in `structuredContent` and normally serializes the same object in a text block in `content`. Media downloads instead put the bytes in a typed MCP content block. Images and audio use their native block types. Other files use an embedded resource with a MIME type and base64 blob. The published output schema and the structured result carry only the MIME type, size and filename, so the bytes are sent once. The adapter's reply, defined in the contract files, also includes `data_base64`, which the hub checks and moves into the content block. The synthetic resource URI identifies the embedded file within the response. A client can use the returned bytes without fetching a separate URL.

Missing or invalid authorization uses the MCP HTTP authorization flow. Malformed JSON-RPC uses protocol errors. Tool execution errors set `isError` and carry a JSON-encoded `ErrorResult` in a text block. Clients may branch on its stable `code`. An optional `reason` gives a fixed, content-free cause for some read failures; the message text for a code and reason pair is fixed by the hub.

Follow a returned `next_cursor` verbatim on the same tool, grant, connection and query. A missing cursor marks the end of the available page sequence. Coverage can still be partial. An empty page is a successful result. Some adapters also document entry points for selecting a source. On WhatsApp, `phone:` selects the history path on the shared messaging reads and `groups:` selects the joined-group directory on `list_threads`.

Ordering depends on the source. WhatsApp’s recent index returns text search matches newest first and thread messages oldest first. Saved pairing history and phone history return both matches and thread messages newest first. Each source breaks timestamp ties by message ID. The shared tools can append history to a recent-index page and later pages can repeat an item from another source. When presenting a conversation chronologically or counting unique messages, deduplicate by message ID within the account and sort the selected records by timestamp. The chat list uses stable conversation IDs, with self-chat first on the initial recent-index page.

Persist each send key in the scope of its user, grant, and connection before dispatch. Bind it to the exact destination and message using a keyed fingerprint. Concurrent retries with identical input must not dispatch twice. Different input with the same key returns conflict. Keep the result or pending record for at least 24 hours. The WhatsApp adapter keeps its records for 48 hours. Clients must not assume a key still prevents a second send after the guaranteed window. After a timeout or crash where provider acceptance is uncertain, return delivery_unknown and retain the pending key. Do not send again unless the provider can establish that the first attempt was never accepted. Accepted means the provider acknowledged the send. It makes no claim about delivery or read receipts.

## Privacy, retirement, and acceptance

The hub and plugins collect no product telemetry. Do not record tool-call histories, message searches, analytics events, crash uploads, or third-party tracking. Persist only state necessary to provide the service, such as grants, paired sessions, a search index, and bounded send-deduplication records. Keep message contents and credentials out of logs. Disclose hosting and assistant providers' independent data handling before real users connect.

When an official connector arrives, compare the account type, operations, and assistants it serves. Mark the superseded adapter deprecated, stop new pairings when a replacement is usable, and let users authorize and test the replacement. Existing grants and secrets never transfer implicitly. Retire the old connection after explicit cutover and cleanup.

Before an implementation is called compatible, exercise these cases with synthetic accounts:

1. Pair two users whose inboxes contain a conversation with the same name. Cross-user search, thread IDs, send destinations, and replayed cursors cannot cross the boundary.
2. Grant `messaging.read` for one assistant and `messaging.send` for another. A read-only send and a write-only search must each fail even when called directly.
3. Submit two concurrent sends with one key. Observe one provider dispatch. Simulate a crash after dispatch and verify the retry reports uncertainty or the original result.
4. Revoke one assistant, then repeat a previously successful call. It must fail while another authorized assistant still works.
5. Restart the adapter, page through partial history, then unlink during reconnect. Confirm the session resumes once after restart and stays disconnected after unlink.
6. Inspect network traffic and persisted data during pairing, reads, sends, and failures. Verify no telemetry is emitted and that failed calls leave no search or message content in logs.
7. Grant a read-and-send preset on one connection, register a new product action, and confirm direct calls to it fail until the user explicitly grants its exact capability. A label change, matching prefix, or grant on another connection cannot authorize it.


Extended WhatsApp actions have individual contract entries in the account, history, message and feed catalogs. The tool schema registry references those entries through relative JSON Schema references. Clients should resolve those references relative to `contracts/tools.schema.json`. Each entry declares its input and result schemas, exact permissions, effects and consent copy. A call whose provider outcome is uncertain returns `delivery_unknown`; the original action key must be reused. Partial history, receipt, Status, poll and call results must retain their coverage and evidence state through every assistant integration.

An app capability may set a human-readable `group` for the consent picker. Categories apply only to the permissions currently offered for that account and assistant. A read-only shortcut may select the union of read-only operation requirements only when that combination enables no modifying operations. Grants always store individual permission IDs.
