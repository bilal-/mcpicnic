# WhatsApp connector coverage

This is the acceptance contract for the personal WhatsApp linked-device adapter. A feature has three independent questions. Can the linked-device protocol supply the data? Does the installed adapter expose an operation with known coverage? Has this assistant been authorized for that operation on this WhatsApp account?

## What a result means

| User question | Source of truth and expected answer |
| --- | --- |
| “Which chats do I have?” | The recent text index lists the self-chat and conversations with eligible texts received since indexing began. A contact record is a known identity. Group membership is a separate live directory. Neither is evidence of a previous direct conversation. |
| “Search WhatsApp for ‘picnic blanket’.” | `search_messages` searches message bodies across the selected account’s indexed direct and group chats. It uses a literal substring and returns matching text with a conversation ID. Zero matches means the phrase was absent from that index. The phone’s own search may find more. |
| “What did we talk about last month?” | A search returns its coverage alongside its results. The text index starts on the first read operation, retains at most 1,000 texts for seven days, and skips history downloads. A missing match gives no information about a complete phone archive. |
| “What groups and communities have I joined?” | Enumerate current membership through the provider with the corresponding per-account directory grant. Preserve the distinction between a group and a community. An unavailable directory must yield an error, rather than an empty membership list. |
| “Did my message go through? Did they read it?” | A successful send means provider acceptance. Delivery or reading requires separate provider receipt evidence tied to the exact account, chat, and outgoing message. Report the highest observed stage, timestamp if supplied, and audience. One group participant’s receipt cannot establish that everyone read it. Absent evidence is unknown. |
| “What’s pinned?” | Distinguish a pinned chat from a pinned message inside a chat, and both from a starred message. Report exactly which surface an installed operation covers and whether it can see pre-existing pins or only observed pin changes. |
| “Show me Status updates.” | WhatsApp’s temporary Status feed is distinct from message receipts, online presence, and a contact’s profile About. Report the supported content type, observation window and expiry. Reading or relaying Status content requires its own grant. |
| “Show me archived chats, photos or videos.” | Archive membership, earlier message history and attachments are separate features. Advertise only what a handler can verify. A plain text index cannot answer these questions. |

## Integration requirements

- Bind the authorization, provider connection and opaque object IDs on every call. Never use an account nickname or contact display name as authority to access a conversation. Ask the user to disambiguate before sending.
- Keep discovery of groups, communities, contacts and receipts independently grantable. A product-wide “read” permission must not silently grow as plugins gain new surfaces.
- For ephemeral content, model expiry, revocation, deletion, offline gaps and restart before storing content. Define where it lives, how long it lives and what the assistant receives. Avoid retaining participant identities when a message-level result suffices.
- Distinguish “provider returned zero items,” “feature unavailable,” “not authorized,” “not observed,” and “history partial.” Never infer that data is syncing from an empty page. For an action with uncertain delivery, surface the uncertainty and reuse its idempotency key.
- Check the manifest, tool schemas, effective operations and user guide against the same version. A schema declaration or library type is insufficient evidence that a user-facing feature works.

## Release evidence

Synthetic integration tests should cover direct and group conversations, overlapping names, mixed grants, two different accounts, revoked access, an empty index, a delayed event and repeated or out-of-order receipts. A group read receipt followed by a delivery receipt must still report read. Exercise real-client tool selection and inspect the user-facing answer on partial data.

For phone acceptance, use a consenting test account and record only pass/fail and versions. Start with an ordinary self-chat text for search. Use a separate consenting recipient to verify delivery/read behavior, and observe one member in a controlled group before claiming group-wide behavior. Verify pins and Status against their corresponding WhatsApp screens, including expiry and deletion. Leave any surface without live evidence labeled accordingly.

The pinned library’s [group directory](https://github.com/tulir/whatsmeow/blob/3fe87b230cba/group.go), [receipt parser](https://github.com/tulir/whatsmeow/blob/3fe87b230cba/receipt.go) and [peer history request](https://github.com/tulir/whatsmeow/blob/3fe87b230cba/send.go) are the primary implementation references. A peer history request needs a known message anchor and a response from the primary device.

### Verifying history on an already-linked device

The protocol also defines a [recent conversations request](https://github.com/tulir/whatsmeow/blob/3fe87b230cba/proto/waE2E/WAWebProtobufsE2E.proto#L940-L943) with a conversation count and a message count per conversation. It takes no known message ID. The schema alone does not establish that a phone will honor it, which chats it will return, or how much history it will supply.

Before advertising historical search, verify the request on an explicitly opted-in test phone. Use distinctive ordinary text in a direct chat and a group before linking. On the already-linked account, search for both without sending a new message, then open each result and verify the chat and text. Record only pass/fail and versions. Check partial or missing responses and enforce the chosen retention policy before offering this to members. This check covers historical text only. Status, receipts and media each require independent verification.

## WhatsApp feature gaps and provider evidence

The product target is everything a member can authorize and their linked WhatsApp device can actually do. The WhatsApp adapter owns its feature catalog. The hub can already register additional permissions and operations. Select-all consent records the actions offered for one account and assistant at the moment of approval.

| Surface | WhatsApp evidence and work left in MCPicnic |
| --- | --- |
| Message and chat history | The current seven-day, 1,000-text index is a MCPicnic retention choice. Verify initial and on-demand retrieval, searchable dates and completeness on a phone. Local retention and access to history are separate product decisions. |
| Communities and groups | The library exposes `GetSubGroups`, `GetGroupInfo`, membership and administration operations. MCPicnic currently lists names. Verify hierarchy, membership, announcement groups and what an ordinary member versus a group admin can do. [Group operations](https://github.com/tulir/whatsmeow/blob/3fe87b230cba/group.go) |
| Message actions | The library exposes builders for reactions, edits, revocations and polls. The message format includes quoted context. MCPicnic sends standalone text. Test each action, including message ownership, provider rejection and time limits. [Send operations](https://github.com/tulir/whatsmeow/blob/3fe87b230cba/send.go) · [Message format](https://github.com/tulir/whatsmeow/blob/3fe87b230cba/proto/waE2E/WAWebProtobufsE2E.proto) |
| Attachments | The library can download and upload media. The connector has no media tools. Test images, documents, voice notes and video through the actual assistant, with per-account access, file-size limits and a defined lifetime for temporary data. [Downloads](https://github.com/tulir/whatsmeow/blob/3fe87b230cba/download.go) · [Uploads](https://github.com/tulir/whatsmeow/blob/3fe87b230cba/upload.go) |
| Channels | The library exposes subscriptions and channel messages. MCPicnic has no channel operations. Test a followed channel independently from group chats and Status. [Channel operations](https://github.com/tulir/whatsmeow/blob/3fe87b230cba/newsletter.go) |
| Status and receipts | A transient event can establish that something happened. Feed completeness, visibility changes, expiry and recipient-level evidence need separate phone tests. The five-minute watches are MCPicnic choices. [Receipt handling](https://github.com/tulir/whatsmeow/blob/3fe87b230cba/receipt.go) |
| Other phone features | Track chat organization, privacy, presence, rich messages and calls separately in discovery. A message format, notification or call rejection method alone does not establish that a linked client can reproduce the complete phone feature. [Privacy](https://github.com/tulir/whatsmeow/blob/3fe87b230cba/privacysettings.go) · [Presence](https://github.com/tulir/whatsmeow/blob/3fe87b230cba/presence.go) · [Calls](https://github.com/tulir/whatsmeow/blob/3fe87b230cba/call.go) |

For each new action, record the library evidence, the tested account role, the observed result on a consenting test phone and the result through the actual assistant. Preserve WhatsApp's own visibility, deletion and expiry rules. When WhatsApp rejects an action or supplies only part of a result, surface that outcome to the caller. A grant alone cannot establish provider support.
