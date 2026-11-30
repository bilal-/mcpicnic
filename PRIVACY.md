# MCPicnic privacy

MCPicnic is an open-source project with an invite-only pilot. This page covers requests to join the pilot and how the project handles access to connected tools.

## Requesting an invitation

Google Forms collects the email address of the Google account you confirm when submitting the form. You can optionally tell us which products you want to connect. We use your response to review your request and contact you about pilot access. The account you choose is the one you will use to sign in to the pilot.

You can ask us to withdraw your request or delete your response through [the project maintainer’s contact form](https://bilal.sh/#contact). Include the email you used for the request so we can locate it. Please keep email addresses and private messages out of public GitHub issues.

## Signing in and authorizing an assistant

The hosted pilot stores your approved Google address and binds it to Google's account identifier. For each assistant authorization, the hub stores your selected app connections, their display names and the exact permissions you approved. Sign-in sessions, authorization codes and assistant tokens are checked against stored digests. An assistant receives its own authorization and never receives your WhatsApp pairing credentials.

You can inspect or revoke an assistant under **Assistant access** in your workspace. Signing out ends your browser session. Revoke the assistant separately when you want its access to end. Accounts and messages shared with an assistant are subject to that assistant provider's own data handling.

## Connecting a tool

Pairing links a tool to MCPicnic. A separate grant controls which actions an assistant can take. For example, when an authorized assistant searches WhatsApp, the search goes to the connector and matching message excerpts may be returned to that assistant. Consider the contents of those excerpts when granting access. Your messaging provider and assistant handle data they receive under their own privacy policies.

The WhatsApp adapter keeps each account’s label and linked-device credentials so it can reconnect after a restart. You can unlink each account independently. If WhatsApp cannot confirm the unlink, remove the device under **Linked devices** on your phone. The pairing code is shown only to the signed-in owner and is drawn in the browser.

The first time an authorized assistant lists WhatsApp chats, searches messages or reads a conversation, MCPicnic starts keeping a private text index for that linked account. It contains new direct and group texts, sender labels, chat identifiers and timestamps. It includes texts sent through MCPicnic after the index starts. Incoming messages marked as disappearing or view-once, and media, are excluded. This recent-text index excludes imported phone history. The limit per linked account is 1,000 texts, up to 16 KiB each, for seven days. Unlinking deletes the local index. Revoking an assistant’s access stops its reads and sends. The linked account can continue indexing for use with other assistants.

MCPicnic keeps a keyed fingerprint and a result for each send attempt for 48 hours so a retry can be recognized even after a restart. The deduplication record stores no message text. The hosted service keeps the index and device state on its encrypted volume. Self-hosted operators control storage encryption and backup retention.

Joined groups, communities, named contacts and receipt checks have separate permissions. A selected directory shares the names the linked device can supply with the authorized assistant. Receipt lookup can watch a known outgoing message for future delivery or read events. The watch is scoped to the assistant authorization, conversation and outgoing message. A check opens a five-minute window. Another check during that window renews it up to the expiry of the source record. It stores opaque identifiers, the observed stage and its timestamp, with no participant names or message bodies. Each account retains at most 1,000 active receipt windows. Revocation blocks further member tool calls immediately; an outstanding observation window can run until its lease expires. The short-lived send record can verify WhatsApp acceptance for new sends on the same conversation. Earlier read or delivery events cannot be reconstructed by waiting.

An optional Status activity watch can observe a new plain-text Status event delivered to this linked device. It reports an opaque ID and times. This activity-only permission does not share authors, text or media. A pin watch is scoped to one known chat and reports an opaque target ID and times for newly observed pin events with a known expiry. Both watches live in process memory, are isolated per assistant grant, and have five-minute renewable observation windows. A disconnect or restart can erase them. Chat settings are a separate permission for checking pinned or archived flags on one known chat. A missing local settings record yields unknown.

When an assistant has both message access and phone-history access for a linked account, an ordinary chat list, search or conversation read can request a temporary phone snapshot. The same requests with message access alone use only the recent-text index. When both permissions are granted, the connector can use a recent message’s WhatsApp ID, chat, direction and time to request earlier messages in just that chat. The request does not send the indexed message body.

Additional permissions can retrieve earlier direct and group conversations from the linked phone. For ten minutes following a new pairing, MCPicnic can hold up to three encrypted download references from the phone in memory. It skips inline message bodies offered before consent. Only a subsequent history request from an authorized assistant can download a referenced bundle into that grant’s cache. Historical texts, chat labels and timestamps stay in a temporary per-account, per-assistant memory cache for up to ten minutes. History details can include stars, pins, reactions and recipient identities or phone numbers for receipts on outgoing messages. Temporary caches expire and are cleared on disconnect. Basic recent-text reads do not authorize phone-history retrieval.

Opening rich items in a chat can retain eligible provider message references, sender and poll metadata in grant-scoped memory for up to 30 minutes. Indexed ordinary texts can retain their provider message ID and the sending participant reference. This lets selected message actions quote or react to an existing search result. These references expire with the indexed text. A native outgoing send with an unknown direct-chat disappearing timer is excluded from local payload retention. Files sent or opened through an assistant are handled in memory and transferred only for the requested action, with a 1 MiB inline limit. Contact cards and locations may identify people or places. Earlier rich items require a separate request for the selected chat. Group membership, invite links, channel posts, privacy settings and blocked contacts can be returned by their respective tools. Assistants and their providers handle returned content according to their policies.

Content access for Status and calls uses a separate ten-minute memory session. Status content can include the author, text, captions, and attachment references, subject to WhatsApp expiry. A call entry may identify the caller and the outcome. During pairing, the phone may send a temporary download reference for a dedicated Status sync. MCPicnic can hold that reference in memory for ten minutes. It fetches Status content only after an authorized Status read. A general phone snapshot request for Status or calls also requires phone-history permission. The provider may return unrelated fields in the protocol envelope. The feed selects only the requested section. A text or media Status that you publish is shared with the configured WhatsApp Status audience. Mutation retry records on encrypted storage contain keyed intent fingerprints and acknowledgments, including pending markers when dispatch is uncertain. They expire after 24 hours. During an active Status session, the linked phone may also deliver an inline Status bundle. During an active call session, newly delivered call-log updates can populate the temporary list. Polling does not extend the original ten-minute session.

MCPicnic sends WhatsApp the name `MCPicnic` when registering a linked device. The device name contains no sign-in email or account label.

WhatsApp receives linked-device traffic when you pair. The library we use also sends WhatsApp a time-derived session identifier after a successful pairing. That notice contains no message text or search history. The [adapter documentation](adapters/whatsapp/README.md) describes this provider behavior.

## Telemetry

MCPicnic and its plugins must collect no product telemetry. This includes analytics, message-search histories, tool-call histories, and automatic crash uploads. Pairing state and permission grants serve a different purpose: they let the connector stay paired and enforce the access you chose. The [adapter protocol](contracts/protocol.md) describes those requirements.

Google hosts the invite form. Its handling of account and form data is covered by [Google’s privacy policy](https://policies.google.com/privacy).
