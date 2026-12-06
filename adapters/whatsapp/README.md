# WhatsApp adapter

This internal service links multiple WhatsApp devices for an authenticated MCPicnic user. Each account has its own label, private SQLite device store and connection ID. The service pairs accounts and executes the WhatsApp operations declared in the [app manifest](../../contracts/examples/whatsapp.json), including text, rich items, directories, history, Status and calls. The gateway manages assistant authorization.

From `adapters/whatsapp`, use the Go version in `go.mod`, CGO enabled, and a C compiler.

```sh
go test -race ./...
go build -trimpath -o mcpicnic-whatsapp .
```

Run a single instance of `./mcpicnic-whatsapp` with an absolute `MCPICNIC_STATE_DIR` on an encrypted volume, accessible only to its service user (mode 0700). The SQLite files contain private linked-device credentials. Encryption at rest depends on the host volume and backup configuration. Set `MCPICNIC_ADAPTER_TOKEN` to a private high-entropy bearer token of at least 32 bytes. The default address is `127.0.0.1:8788`; `MCPICNIC_LISTEN_ADDR` must specify a loopback IP. The service does not log requests, QR codes, or provider events. Importing pairing history requires a choice by the account owner.

The authenticated gateway supplies `Authorization: Bearer <token>` and `X-MCPicnic-Owner` (stable identity derived on the server) on every setup request. It must strip any caller-supplied copies of those headers, authenticate the browser, and protect state-changing requests against cross-site submission. Derive all `X-MCPicnic-*` headers at the gateway, including the grant and capability headers used for operations below. Keep the adapter behind a private gateway and disable request/response body capture at each hop. QR payloads are short-lived pairing credentials. Return them only to their authenticated owner, render them locally, and never send them to an assistant.

| Method and path | Result |
| --- | --- |
| GET /healthz | 204 (bearer only) |
| POST /v1/pairings | Send JSON `{"label":"Personal"}`. Optional `"history":{"catalogue":true,"text_days":7}` enables pairing import. A text window of 0 saves no text. A window of 7 or 30 days requires `catalogue: true`. Omitting `history` leaves both choices off. Returns 201 and the first QR or terminal pairing status. One pending attempt per owner. |
| GET /v1/pairings/current | Pending pairing status for the owner after a browser reload, or 204 if none is active. |
| GET /v1/pairings/{attempt_id} | Current [pairing status](../../contracts/pairing.schema.json), including fresh challenges as they rotate. |
| DELETE /v1/pairings/{attempt_id} | Ends a pending attempt and returns its terminal status. |
| GET /v1/connections | `{"connections":[{"connection_id":"…","label":"Personal","status":"ready"}]}`. Device status may also be `offline` or `needs_pairing`. |
| DELETE /v1/connections/{connection_id}/history | Turn off and erase the saved pairing import for this owner and connection. Return 204 and keep the device linked. |
| DELETE /v1/connections/{connection_id} | Stops the connection, removes local device state and returns 204. If WhatsApp cannot confirm remote unlink, returns 502 with `remote_unlink_unconfirmed`: remove the device in WhatsApp → Linked devices on the phone. |

Every new connection registers with WhatsApp as `MCPicnic`. WhatsApp controls how it displays that name in **Linked devices**. The account label stays in MCPicnic. Existing linked devices retain their original registration.

For the optional pairing import, the adapter asks for up to 30 days of history and a 32 MiB full-sync transfer. It accepts eligible initial, recent and full chunks during the ten-minute pairing window. Each chunk is limited to 8 MiB compressed and 32 MiB expanded. The phone controls which chunks it supplies. Saved chat labels, native message references and optional text are encrypted with a key in the account directory. Protect the volume and its backups together. The owner’s erase action deletes the imported rows and key. Import applies delivered message and chat redactions across later chunks. If storage fails partway through a privacy deletion, the adapter uses a content-free recovery marker to finish erasing the import before serving it again.

Linked connections resume after restart. Interrupted attempts expire locally; if the process stopped during a scan or unlink, check Linked devices on the phone for the interrupted device. Terminal unsuccessful attempts remain queryable for ten minutes while the process runs. The adapter returns 404 for unknown IDs and for another owner's IDs. A second simultaneous pairing for the same owner returns 409. A caller can list connections to reconcile the outcome of a lost response.

WhatsApp receives the linked-device traffic needed to provide the service. At the pinned release, whatsmeow also sends WhatsApp a `unified_session` identifier after successful pairing. It carries an ID derived from a timestamp, with no message text or search history. Its public interval setting controls subsequent connection notices; it does not turn off the initial pairing notice. MCPicnic sends no analytics to a separate collector.

## Messaging operations

The private HTTP route is `POST /v1/connections/{connection_id}/operations/{operation}`. The gateway must verify the active grant for the operation and connection before every call, including retries. Forward the server-derived owner and stable grant ID as `X-MCPicnic-Owner` and `X-MCPicnic-Grant`, along with the adapter bearer token. Treat the adapter token as authority to act on all connections. Keep this listener private. JSON request bodies use the [tool schemas](../../contracts/tools.schema.json) with the connection ID in the URL. Success returns HTTP 200. Operation failures return `{"code":"…","message":"…"}`, sometimes with a content-free `reason` such as `account_offline`, `history_session_ended`, `history_busy`, `media_expired` or `attachment_too_large`. The hub forwards only reasons it knows, and only for read-only tools. `wrong_item_kind` means the item exists but is not the kind the tool needs, such as poll results for a text message, an RSVP to a non-event, an edit of a non-text message, or forwarding a poll.

| Operation | Granted capability | Behavior |
| --- | --- | --- |
| `list_threads` | `messaging.read` | Lists **Message yourself** first, followed by conversations in the index. Each result includes an opaque conversation ID and a label. When the grant also holds `whatsapp.groups_read`, a group shows its current subject. The adapter keeps subjects in memory for up to five minutes and never writes them to disk. If it cannot refresh them, the placeholder label is shown instead. If the group permission is removed during the call, the hub withholds the list. Otherwise the label is a placeholder. |
| `search_messages` | `messaging.read` | Searches for a literal substring in eligible text, newest first. |
| `read_thread` | `messaging.read` | Returns eligible text in a known conversation, oldest first. |
| `send_message` | `messaging.send` | Sends up to 4,096 Unicode characters to an opaque conversation ID learned from this account. |

These are the private adapter’s recent-index operations. At the MCP endpoint, the hub can combine their results with saved pairing history or a new phone request when the grant includes history access. The recent chat list is ordered by opaque conversation ID. Search matches message bodies. To find a person by name, use the contact directory.

The three read operations default to 25 results and allow up to 100 per page. Pass the returned cursor with the same operation, grant, connection and search terms. All pages report partial history. A newly activated inbox can return the self thread while its message index is empty.

The first successful recent-index chat list, text search or thread read activates the connection’s live text index. It records eligible subsequent direct and group texts, including eligible acknowledged sends through this adapter. Incoming view-once, disappearing, spoiler and media events are excluded. The recent-text index never downloads a history archive. A separately authorized history tool can download a bounded phone response into a temporary per-grant cache. Each connection retains its latest 1,000 indexed texts, up to 16 KiB per text, for up to seven days. Reads apply the cutoff immediately. The service purges expired rows at startup and every minute while running, and removes the local index on unlink. Stored data includes text, chat identifiers, sender labels and timestamps. Keep the state volume and any backups encrypted and set backup retention to match your policy.

A send reserves its key on disk before dispatch. Reusing the key with the same grant, connection, text and destination returns the recorded acknowledgment or `delivery_unknown`. Different content returns `conflict`. Acknowledgment means WhatsApp accepted the send. A timeout, concurrent attempt or process interruption can leave delivery uncertain. Reuse the same key to check without redispatching. Avoid creating a fresh key unless the user intends a separate send. Send fingerprints and acknowledgments expire after 48 hours. The adapter rejects new sends if a connection reaches 8,192 retained keys. Queries, tool invocations and send bodies are never written to a log.


### WhatsApp directories and receipts

Each directory uses its own explicit permission. A directory request accepts optional `limit` and `cursor`. The response contains `items` with `id` and `label`, and a `next_cursor` when more results are available. Directory requests leave the text index inactive until a messaging read requests it.

| Operation | Required capability | What it lists |
| --- | --- | --- |
| `whatsapp_list_groups` | `whatsapp.groups_read` | Groups the account has joined. The provider supplies group subjects. |
| `whatsapp_list_communities` | `whatsapp.communities_read` | Parent communities among the account’s memberships. |
| `whatsapp_list_contacts` | `whatsapp.contacts_read` | Named direct identities already known to the linked device. Contact presence alone does not establish a conversation history. |
| `get_message_receipt` | `whatsapp.receipts_read` | Evidence of provider acceptance, delivery or reading for one known outgoing message in a known conversation. |

The group directory uses whatsmeow’s read-only participating-groups transport, skipping participant and description requests. It parses only subjects, group IDs and the community-parent marker. Contact discovery reads the device’s existing contact and identity stores. The adapter does not create a persistent copy of these directories.

Group and contact IDs are encrypted for the connection and grant. They expire within an hour. Listing the same group, community, contact or channel again under the same grant in the same half hour returns the same ID, so the group directory, the community subgroup list and the `groups:` chat list agree on a group. Member and post IDs stay random on every listing, so a member ID cannot link one participant across groups. The gateway must check the matching live directory permission alongside the ordinary read, send or receipt permission and forward that directory capability in `X-MCPicnic-Directory-Capability`. Account actions also accept these IDs as `target_id` or `member_id`. For those, the gateway sends `X-MCPicnic-Target-Capabilities`: one space-separated list of the directory permissions (`whatsapp.groups_read`, `whatsapp.contacts_read`, `whatsapp.communities_read`) that the grant still holds. Member IDs from group, community, join-request and blocked-contact lists carry the permission of the list that issued them (`whatsapp.members_read`, `whatsapp.community_members_read`, `whatsapp.join_requests_read` or `whatsapp.blocks_read`), and the gateway lists those permissions in the same header. The adapter refuses a directory or member ID whose permission is not listed, so deploy a gateway that sends this header before deploying an adapter that requires it. Community IDs can only identify a community. A read of a newly discovered group or contact can return an empty partial page. A directory lookup alone does not download archived messages. Re-list after a directory handle expires. Preserve the original send key to check a previous attempt without dispatching it again.

The first permitted receipt check for an identifiable outgoing message starts a five-minute observation window for this grant and message. A later check renews the window while the source is retained. Each account keeps at most 1,000 such windows. The response includes `state`, `audience` and `coverage`, and can include the observation time, window and recipient scope. Missing receipt evidence is reported as unknown. A group result reflects a receipt from at least one recipient. It never promises all members received or read the message. The watch does not store a participant list or message content.


### Recent activity and known chat settings

| Operation | Required capability | What it returns |
| --- | --- | --- |
| `whatsapp_list_status_activity` | `whatsapp.status_activity_read` | Metadata for ordinary text Status events observed during this grant’s short watch. |
| `whatsapp_list_observed_pins` | `whatsapp.pins_read` | Metadata for new supported pin events observed during a watch of one known conversation. |
| `whatsapp_get_chat_settings` | `whatsapp.chat_settings_read` | The linked device’s known pinned-chat and archived-chat flags for one conversation. If the device has no record, both fields are null and coverage is unknown. |

The Status operation takes an empty object. Pins and settings require `conversation_id`. A directory handle also requires the live directory permission that issued it. An activity lookup starts or renews a five-minute watch. The service holds at most 64 watches per account and 16 items per watch in memory. Restarting clears the watches. Each observed item contains an opaque event identifier, an observation time and an expiry. No Status text, sender, media, pin contents or participant identifiers are returned. These operations do not enumerate the phone’s existing 24-hour feed, fetch old pinned messages, or start the text index.

For a pin lookup, the gateway may also send `X-MCPicnic-Message-Read: 1` after confirming this same live grant has ordinary message-read permission on this connection. This lets the result identify a matching indexed message for reading. A pin-only grant receives a grant-scoped event ID.


## Extended operations

The hub registers phone-history, rich message, account administration, Status and call tools from the [WhatsApp manifest](../../contracts/examples/whatsapp.json). New actions travel through the same owner-scoped operations endpoint. Explicit history requests can download a bounded, authenticated provider response for this grant. The recent-text index remains separate. For supported actions, phone-dependent behavior, lifetimes and media limits see [WhatsApp coverage](../../contracts/whatsapp.md) and [privacy](../../PRIVACY.md).

For targeted phone history, the hub forwards `X-MCPicnic-Message-Read: 1` only with recent-message access on the same account. This lets the adapter use an eligible, unexpired native message reference as the starting point for a chat-specific request.

For a named direct contact without an indexed message, resolve the name with `whatsapp_list_contacts` on the selected account. Pass the resulting contact handle to `whatsapp_read_history` with `chat_only: true` and the matching directory capability. The adapter can request that one conversation without a starting message. Check `request_scope`, `anchor_status` and `sync_state` before interpreting an empty page. A WhatsApp server acknowledgement records submission. Once a message arrives, call `whatsapp_request_older_history` with the same connection and conversation ID, then read that conversation again. The adapter chooses the earlier starting message. See the [WhatsApp guide](../../contracts/whatsapp.md) for the assistant-facing flow.

A late reply must match a live request ID and its original grant session. A timeout does not identify which device or transport caused the delay.

On the first page of a conversation, the hub sends `X-MCPicnic-History-Wait: 1` to `whatsapp_read_history`. An empty pending chat-specific read can wait up to nine seconds for the original request to complete. The status-only probe remains immediate.

The hub requests content-free submission status on phone-history reads using `X-MCPicnic-History-Status: 1`. Scope and send status describe only the current grant’s temporary session. WhatsApp transport acknowledgements for incoming history notifications are handled by whatsmeow independently of permission checks on downloads.

For a consented operator check, the trusted service can set `X-MCPicnic-History-Probe: start` on a single known chat read with both history-status and message-read headers. It returns just the chat request state, send status, scope and count of eligible cached messages. The `poll` form observes the same grant and chat until expiry without starting or retrying a request. Neither form returns message content, account IDs, chat IDs or participant names.

For a chat attachment, use the message ID from `whatsapp_list_message_items` with `whatsapp_download_media` on the same connection and conversation. The private HTTP result contains base64 data, MIME type, size and a filename when available. The hub converts this into an MCP image, audio or embedded file resource. The limit is 1 MiB of original content. The assistant client controls how the user opens or saves the result.

The hub can also request a bounded wait on targeted historical details and rich-item requests. Details use an indexed native message reference only when the adapter also receives the selected account’s message-read capability. For community members, group join requests and invite links, a provider permission refusal returns `provider_forbidden`. A provider query rejection can return `provider_request_rejected`. See the [result interpretation guide](../../contracts/whatsapp.md#interpreting-partial-or-refused-results).

For historical poll recovery, pass `anchor_after` to `whatsapp_request_history_items` to require a later starting message in the same chat. The hub can send `X-MCPicnic-Rich-Read: 1` with message and rich-item read access. On eligible follow-up reads it supplies `X-MCPicnic-History-Read: 1` when the same grant also has history access. `X-MCPicnic-Contact-Reference: 1` additionally requires contact access and permits an exact match against local named contacts. Derive these headers from the active grant on the selected connection. The [WhatsApp guide](../../contracts/whatsapp.md#limits-and-evidence) lists the operations and results in order.
