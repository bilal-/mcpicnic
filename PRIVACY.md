# MCPicnic privacy

MCPicnic is an open-source project with an invite-only pilot. This page covers requests to join the pilot and how the project handles access to connected tools.

## Requesting an invitation

Google Forms collects the email address of the Google account you confirm when submitting the form. You can optionally tell us which products you want to connect. We use your response to review your request and contact you about pilot access. The account you choose is the one you will use to sign in to the pilot.

You can ask us to withdraw your request or delete your response through [the project maintainer’s contact form](https://bilal.sh/#contact). Include the email you used for the request so we can locate it. Please keep email addresses and private messages out of public GitHub issues.

## Signing in and authorizing an assistant

The hosted pilot stores your approved Google address and binds it to Google's account identifier. For each assistant authorization, the hub stores your selected app connections, their display names and the exact permissions you approved. Sign-in sessions, authorization codes and assistant tokens are checked against stored digests. An assistant receives its own authorization and never receives your WhatsApp pairing credentials.

Under **Assistant access**, choose **Edit permissions** beside a shared account to change what the assistant can do on its next request. Clearing all permissions hides that account from the assistant. Choose **Revoke** to end the entire assistant authorization. Signing out ends your browser session. Revoke the assistant separately when you want its access to end. Accounts and messages shared with an assistant are subject to that assistant provider's own data handling.

## Pairing a WhatsApp account

Pairing links a tool to MCPicnic. A separate grant controls which actions an assistant can take. For example, when an authorized assistant searches WhatsApp, the search goes to the connector and matching message excerpts may be returned to that assistant. Consider the contents of those excerpts when granting access. Your messaging provider and assistant handle data they receive under their own privacy policies.

The WhatsApp adapter keeps each account’s label and linked-device credentials so it can reconnect after a restart. You can unlink each account independently. If WhatsApp cannot confirm the unlink, remove the device under **Linked devices** on your phone. The pairing code is shown only to the signed-in owner and is drawn in the browser.

MCPicnic sends WhatsApp the name `MCPicnic` when registering a linked device. The device name contains no sign-in email or account label.

WhatsApp receives linked-device traffic when you pair. The library we use also sends WhatsApp a time-derived session identifier after a successful pairing. That notice contains no message text or search history. See the [adapter documentation](adapters/whatsapp/README.md).

## Recent texts and send retries

The first time an authorized assistant uses the recent-text index to list WhatsApp chats, search or read a conversation, MCPicnic starts indexing eligible new texts for that linked account. It contains new direct and group texts, sender labels, chat identifiers and timestamps. It can include eligible texts sent through MCPicnic after the index starts. Incoming messages marked as disappearing or view-once, and media, are excluded. This recent-text index excludes imported phone history. The limit per linked account is 1,000 texts, up to 16 KiB each, for seven days. Unlinking deletes the local index. Revoking an assistant’s access stops its reads and sends. The linked account can continue indexing for use with other assistants.

MCPicnic keeps a keyed fingerprint and a result for each send attempt for 48 hours so a retry can be recognized even after a restart. The deduplication record stores no message text. The hosted service keeps the index and device state on its encrypted volume. Self-hosted operators control storage encryption and backup retention.

## Directories, receipts and activity watches

Joined groups, communities, named contacts and receipt checks have separate permissions. A selected directory shares the names the linked device can supply with the authorized assistant. Receipt lookup can watch a known outgoing message for future delivery or read events. The watch is scoped to the assistant authorization, conversation and outgoing message. A check opens a five-minute window. Another check during that window renews it up to the expiry of the source record. It stores opaque identifiers, the observed stage and its timestamp, with no participant names or message bodies. Each account retains at most 1,000 active receipt windows. Revocation blocks further member tool calls immediately. An outstanding observation window can run until its lease expires. The short-lived send record can verify WhatsApp acceptance for new sends on the same conversation. An active rich-item watch can establish the identity of an outgoing poll for a receipt lookup when the grant still has message and rich-item read access. The receipt watch expires no later than its source. Earlier read or delivery events cannot be reconstructed by waiting.

An optional Status activity watch can observe a new plain-text Status event delivered to this linked device. It reports an opaque ID and times. This activity-only permission does not share authors, text or media. A pin watch is scoped to one known chat and reports an opaque target ID and times for newly observed pin events with a known expiry. Both watches live in process memory, are isolated per assistant grant, and have five-minute renewable observation windows. A disconnect or restart can erase them. Chat settings are a separate permission for checking pinned or archived flags on one known chat. A missing local settings record yields unknown.

## Optional history at pairing

Before you scan a new WhatsApp pairing code, you can choose to keep a list of chats WhatsApp supplies. The list includes chat names, identifiers and references to eligible messages that can help retrieve older messages. MCPicnic can keep up to 1,000 imported chats for 30 days. A saved text can include the sender label or identifier, chat and timestamp. You can separately choose to keep up to 1,000 ordinary texts for 7 or 30 days measured from when each message was sent. WhatsApp can include message text in the transfer for any of these opt-in modes. With the chat list alone, MCPicnic reads the transfer to identify chats and message references, then discards the text. Both choices default to off, including on connections created before this feature. If you enable searchable text, the form preselects 30 days.

The adapter encrypts saved chat labels, message references and text with a separate key for each linked account. It stores the key and data on the hosted service’s encrypted volume. An assistant needs phone-history permission on that account to read the import. Revoking an assistant ends its access. The owner can turn off and erase the import from **Your connections** while keeping WhatsApp linked. Erasing the import also removes its encryption key. A separately authorized assistant can still read eligible messages from the recent index or request them again from the phone. Unlinking removes the local account data. WhatsApp controls the contents of a pairing transfer and can supply only part of the history. This option covers direct and group chats. Media files, Status and call records use their separate tools.

MCPicnic removes affected saved material when WhatsApp reports a message deletion, chat clear, block, chat lock, or a switch to disappearing messages. If WhatsApp reports a change without identifying the affected chats, the adapter can clear a broader set. For example, a block-list reload without contact identifiers clears the saved direct chats. If the adapter clears the direct-chat catalogue after a block-list change or conflicting addresses, it keeps one local reason with the import for up to 30 days. The reason contains no chat identifiers, names, or message content. Erasing the import removes it.

## Temporary phone history

An ordinary chat list, search or conversation read can request a recent account-wide snapshot when the assistant has both message and phone-history access. For a direct conversation, contact permission can help resolve the person from the linked account’s address book. With a verified direct-chat address, MCPicnic can ask WhatsApp for just that chat even if it has no saved message. When paging from a known message, the request can include its WhatsApp ID, chat, direction and timestamp. The message body stays out of that request. An assistant can set `chat_only: true` on a conversation read to keep the request scoped to that chat.

Additional permissions can retrieve earlier direct and group conversations from the linked phone. For ten minutes following a new pairing, MCPicnic can hold up to three encrypted download references from the phone in memory. With pairing history off, it discards inline chat history unless an authorized assistant already has an active phone-history request during that pairing window. An authorized historical read can open a referenced bundle for that grant. Historical texts, chat labels and timestamps stay in a temporary per-account, per-assistant memory cache for up to ten minutes. History details can include stars, pins, reactions and recipient identities or phone numbers for receipts on outgoing messages. Temporary caches expire and are cleared on disconnect. Basic recent-text reads do not authorize phone-history retrieval.

## Disappearing messages and phone-sent polls

The linked adapter can remember a disappearing-message setting and its change time from an authorized history response, opted-in pairing history, or an eligible WhatsApp setting update. It uses account-specific keyed identifiers to match a chat’s phone-number and linked-device addresses when WhatsApp supplies both. Unlinking deletes these records. A poll or extended text sent by the primary phone can supply an explicit zero expiration for that item alone. Missing duration, disappearing messages and after-read protection do not authorize retaining the live outgoing payload.

For a phone-poll capture test, the assistant can explicitly request a five-minute test in a direct chat. MCPicnic generates a random title and two options. Only a matching test can set the result on that assistant’s watch. The diagnostic stores the generated values, expiry and result in temporary memory. It records no other poll activity or message content and sends no analytics. Sending the test poll from the phone shares it with that chat’s recipient as usual.

## Attachments and other message items

When an assistant requests older rich items using a previously returned chat ID, MCPicnic can match that ID to an unexpired entry in the saved pairing catalogue. If the same grant also has contact access, the adapter can check the linked account’s local named contacts for an exact match. This lookup returns no address book or contact labels to the assistant. It can request earlier items from WhatsApp for the matched chat. Reusing a reference recovered this way requires the relevant permissions to remain active on the same account and grant.

Opening rich items in a chat can retain eligible provider message references, sender and poll metadata in grant-scoped memory for up to 30 minutes. Indexed ordinary texts can retain their provider message ID and the sending participant reference. This lets selected message actions quote or react to an existing search result. These references expire with the indexed text. A native outgoing send with an unknown direct-chat disappearing timer is excluded from local payload retention. Contact cards and locations may identify people or places. Earlier rich items require a separate request for the selected chat. Group membership, invite links, channel posts, privacy settings and blocked contacts can be returned by their respective tools. Assistants and their providers handle returned content according to their policies.

For a chat attachment download, the assistant needs message-read and media-download permissions on the selected account. Finding the attachment in a chat also requires permission to list message items. Status media has its own permissions. The adapter handles the file in memory and returns up to 1 MiB of file data per request. The assistant provider receives the bytes and metadata, which can include the MIME type, size and filename. How you preview or save the file depends on the assistant. Files sent through an assistant also use memory and have the same 1 MiB inline limit. Revoking access cannot erase a copy already delivered. A web link in a message shares the URL with the assistant. Opening a private resource at that address requires access to the external service.

## Status, calls and changes to your account

Content access for Status and calls uses a separate ten-minute memory session. Status content can include the author, text, captions, and attachment references, subject to WhatsApp expiry. A call entry may identify the caller and the outcome. During pairing, the phone may send a temporary download reference for a dedicated Status sync. MCPicnic can hold that reference in memory for ten minutes. It fetches Status content only after an authorized Status read. A general phone snapshot request for Status or calls also requires phone-history permission. The provider may return unrelated fields in the protocol envelope. The feed selects only the requested section. A general pairing bundle can supply Status or call records only when the same grant has explicitly requested that feed’s historical snapshot. During an active Status session, the linked phone may also deliver an inline Status bundle. During an active call session, newly delivered call-log updates can populate the temporary list. Polling does not extend the original ten-minute session.

A text or media Status that you publish is shared with the configured WhatsApp Status audience. Mutation retry records on encrypted storage contain keyed intent fingerprints and acknowledgments, including pending markers when dispatch is uncertain. They expire after 24 hours.

## Telemetry

MCPicnic and its plugins must collect no product telemetry. This includes analytics, message-search histories, tool-call histories, and automatic crash uploads. Pairing state and permission grants serve a different purpose: they let the connector stay paired and enforce the access you chose. The [adapter protocol](contracts/protocol.md) describes those requirements.

Google hosts the invite form. Its handling of account and form data is covered by [Google’s privacy policy](https://policies.google.com/privacy).
