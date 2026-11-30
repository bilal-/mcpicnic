# WhatsApp connector coverage

This is the acceptance contract for the personal WhatsApp linked-device adapter. A feature has three independent questions. Can the linked-device protocol supply the data? Does the installed adapter expose an operation with known coverage? Has this assistant been authorized for that operation on this WhatsApp account?

## What to test in Claude

Use a connected personal WhatsApp account. Reauthorize the assistant to choose the new permissions. **Select all available actions** includes actions that send, publish, edit, delete and manage accounts or groups. Reading history alone only needs **Retrieve WhatsApp history**. Each grant belongs to one member and the chosen accounts. Call `list_inboxes` with `include_coverage: true` for installed features and allowed operations on each account.

| Ask the assistant | Operations and expected result |
| --- | --- |
| “Find a phrase from before I paired, then open the conversation.” | Search phone history, list its chats or read a historical conversation. The adapter requests 50 recent conversations with 50 messages each. During the ten minutes after a new pairing an authorized history request can also consume a history bundle the phone offered at pairing. A known earlier message can anchor a further 50-message request for that chat. The phone chooses what it returns. Check `sync_state`: pending, received, failed or timed out. A timeout is not an empty inbox. |
| “Show the groups in this community and the members of this group.” | Community and group directories expose opaque handles for subgroups, participants, roles and invitations. Membership and admin privileges control which lookups and changes WhatsApp will accept. |
| “Reply to that message, react with an emoji, or forward this photo.” | Rich-message tools use verified provider references for a specific chat. Open recent message items or request historical items for that chat first. Quoted replies, reactions, forwarding eligible text/media, edits and revocations have separate permissions. Edits and revocations depend on ownership and WhatsApp’s time limits. |
| “Open this attachment or send this voice note.” | Media tools support available images, videos, audio, documents and stickers. The inline file limit is 1 MiB. The adapter verifies the provider media reference and content integrity. Downloaded media is returned to the assistant. The assistant client must support the corresponding content type. |
| “Create a poll or show me the results.” | Create and vote on supported polls. Group event invitations and RSVPs use native WhatsApp event messages. The tally counts available observed votes and reports partial coverage. |
| “Which messages are starred or pinned? Who read this?” | Ask for historical details on a known chat or message for available flags, pin events, reactions and recipient-level evidence for your outgoing messages. Chat settings, live pin observation, message pin/unpin and star/unstar are separate operations. A generic group receipt can establish that at least one recipient saw a message. Missing evidence is unknown. |
| “What Status updates can I see?” | List delivered, unexpired Status items, or ask for a phone snapshot when both Status and history access are granted. Read text, authors and captions, download available attachments, or explicitly publish text or media to the account’s configured audience. When the phone offers a dedicated Status sync at pairing, an authorized Status read can fetch it during the next ten minutes. Some phone snapshots omit Status entirely. The connector cannot establish that its page contains every item on the phone. |
| “Show followed channels, then open one.” | Read available channel posts. Separate management tools can follow/unfollow, mute or react. Organization, privacy, group administration and presence tools are limited by the member’s role and provider settings. |
| “Did I miss a WhatsApp call?” | Read observed call events and request available phone call-log records. A currently ringing call can be declined. Starting, answering and carrying voice or video are unavailable through the linked-device library. |

<a id="whatsapp-feature-gaps-and-provider-evidence"></a>
<a id="verifying-history-on-an-already-linked-device"></a>

## Limits and evidence

The November 30 pilot retest used Claude with a read-only WhatsApp grant. The following outcomes are from that account.

| Live check | Outcome |
| --- | --- |
| Known group | Older messages, unread state, reactions and attachments were visible. One image downloaded successfully. |
| Account-wide chat list | The phone history page remained empty while the known group was readable. |
| Earlier calls and Status | The requests remained pending or timed out. No historical call record or Status item was verified. |
| Community roster, join requests and group invite link | WhatsApp refused each lookup. The response did not identify the account’s role. |
| Poll tally, delivery/read receipts and online presence | No matching live example was available. |


The ordinary chat list, message search and thread read can also return phone history when that account grants both message reading and phone history. Their inputs stay the same. For an older conversation, a client can pass `cursor: "phone:"` to any of these three tools to go directly to the phone, even if it has cached an earlier tool list. Otherwise it gets indexed results first, followed by available phone results. Follow `next_cursor` for more. A pending, timed-out or failed phone request is reported in `history_note`. An empty partial snapshot cannot establish that there are no earlier messages.

An empty first phone chat page can include a separate `indexed_page` when the same account also grants message reading. Its entries and cursor come from the recent index. Use its cursor with `list_threads`. Only the top-level threads and cursor on that phone page refer to historical results. The first index page includes the self-chat even if it has no indexed messages. Neither list establishes how many chats exist on the account.

If an account-wide request times out, an authorized `read_thread` using `cursor: "phone:"` can request up to 50 earlier messages in one conversation using a known native message as a starting point. A recently indexed ordinary text can supply that starting point even if the account-wide snapshot has never arrived. An assistant with group-directory access can also use `list_threads` with `cursor: "groups:"` to get current memberships. Group names are available independently of message history. A request can time out after 90 seconds and still receive a matching late reply within its original ten-minute history session. A correlated reply that cannot be downloaded or decoded reports a failure. The history page can also report whether the lookup targeted one chat or the account and whether WhatsApp’s server acknowledged submission. Only a received snapshot establishes that history came back. A first-page chat read waits up to nine seconds for a pending chat-specific reply. If it arrives in that window, the same tool call returns the earlier texts. A slower reply remains eligible during the session.

### Interpreting partial or refused results

* A group or community directory lists memberships. The complete account chat list, Status archive and call history still depend on what the linked phone supplies. A returned snapshot can omit a section.
* For older attachments or polls, select a known chat, request its historical items, and then list its items. For historical settings, pins or recipient receipts, ask for details in that chat. With an eligible starting message, these operations can request an earlier page of up to 50 messages in just that conversation. An empty result does not confirm that WhatsApp has no such item. For details about one chat or message, a received snapshot includes `target_observed`: false means its available metadata contained no matching evidence.
* Status and call history use a general recent-conversations request. WhatsApp can leave it unanswered or return a bundle without either section. The tools return a `snapshot_note` explaining the state alongside the available observations. Status and call snapshots accept a matching late reply in their existing ten-minute session. Polling that session does not continually send a new request. A call-log update received during an authorized watch can also supply a call record.
* For a community roster, start with an ID returned by the community directory. For a group invite or join requests, use an ID returned by the group directory. `access_denied` can indicate an MCPicnic grant or handle issue. `provider_forbidden` means the upstream account or operation was refused. The error alone cannot establish a member’s administrative role.
* A submitted presence change records dispatch to WhatsApp. Delivery, a read receipt, an observed presence change and a phone snapshot each require their own evidence.

The default recent-text index contains up to 1,000 ordinary direct and group texts for seven days after the first recent-text read. Historical requests use separate grant-scoped memory for up to ten minutes, bounded to 5,000 texts and 8 MiB per history session. Text retrieval, per-chat attachment retrieval, and detailed metadata are separate permissions. The adapter excludes view-once and disappearing content from these snapshots. An expired media reference may fail even when a text message is searchable.

Outgoing ordinary messages apply a known disappearing timer. A group lookup checks the native group setting. A previously paired direct chat can have an unknown setting until an authoritative event or phone snapshot supplies it. In that case the connector uses native sending, does not cache the outgoing payload and reports `chat_timer: unknown`. Check the sent message on the phone when its expiry matters.

Tests use synthetic accounts, typed WhatsApp events, compressed phone responses, grant isolation checks, storage and retry regressions, and actual MCP discovery. Synthetic results establish the connector’s behavior on these inputs. A real phone must confirm the returned history window, visibility, media availability and role restrictions. To verify historical search, use a distinctive text in both a group and a direct chat from before pairing. Open each match in Claude and compare it with WhatsApp on the phone. Test sending, publishing and destructive actions only with content intended for that test.

The operation schemas and current feature coverage are linked from the [WhatsApp manifest](examples/whatsapp.json) and [tool schemas](tools.schema.json). Provider evidence includes [phone history requests](https://github.com/tulir/whatsmeow/blob/3fe87b230cba/send.go), [phone snapshot fields](https://github.com/tulir/whatsmeow/blob/3fe87b230cba/proto/waHistorySync/WAWebProtobufsHistorySync.proto), [community and group actions](https://github.com/tulir/whatsmeow/blob/3fe87b230cba/group.go), [media downloads](https://github.com/tulir/whatsmeow/blob/3fe87b230cba/download-to-file.go), [Status audiences](https://github.com/tulir/whatsmeow/blob/3fe87b230cba/broadcast.go), and [calling support](https://github.com/tulir/whatsmeow/blob/3fe87b230cba/call.go).
