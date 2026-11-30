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

The first time an authorized assistant lists WhatsApp chats, searches messages or reads a conversation, MCPicnic starts keeping a private text index for that linked account. It contains new direct and group texts, sender labels, chat identifiers and timestamps. It includes texts sent through MCPicnic after the index starts. Incoming messages marked as disappearing or view-once, and media, are excluded. Earlier WhatsApp history is not imported. The limit per linked account is 1,000 texts, up to 16 KiB each, for seven days. Unlinking deletes the local index. Revoking an assistant’s access stops its reads and sends. The linked account can continue indexing for use with other assistants.

MCPicnic keeps a keyed fingerprint and a result for each send attempt for 48 hours so a retry can be recognized even after a restart. The deduplication record stores no message text. The hosted service keeps the index and device state on its encrypted volume. Self-hosted operators control storage encryption and backup retention.

Joined groups, communities, named contacts and receipt checks have separate permissions. A selected directory shares the names the linked device can supply with the authorized assistant. Receipt lookup can watch a known outgoing message for future delivery or read events. The watch is scoped to the assistant authorization, conversation and outgoing message. A check opens a five-minute window. Another check during that window renews it up to the expiry of the source record. It stores opaque identifiers, the observed stage and its timestamp, with no participant names or message bodies. Each account retains at most 1,000 active receipt windows. Revocation blocks further member tool calls immediately; an outstanding observation window can run until its lease expires. The short-lived send record can verify WhatsApp acceptance for new sends on the same conversation. Earlier read or delivery events cannot be reconstructed by waiting.

An optional Status activity watch can observe a new plain-text Status event delivered to this linked device. It reports an opaque ID and times. It never stores or returns the author, text, or media. A pin watch is scoped to one known chat and reports an opaque target ID and times for newly observed pin events with a known expiry. Both watches live in process memory, are isolated per assistant grant, and have five-minute renewable observation windows. A disconnect or restart can erase them. Chat settings are a separate permission for checking pinned or archived flags on one known chat. A missing local settings record yields unknown.

MCPicnic sends WhatsApp the name `MCPicnic` when registering a linked device. The device name contains no sign-in email or account label.

WhatsApp receives linked-device traffic when you pair. The library we use also sends WhatsApp a time-derived session identifier after a successful pairing. That notice contains no message text or search history. The [adapter documentation](adapters/whatsapp/README.md) describes this provider behavior.

## Telemetry

MCPicnic and its plugins must collect no product telemetry. This includes analytics, message-search histories, tool-call histories, and automatic crash uploads. Pairing state and permission grants serve a different purpose: they let the connector stay paired and enforce the access you chose. The [adapter protocol](contracts/protocol.md) describes those requirements.

Google hosts the invite form. Its handling of account and form data is covered by [Google’s privacy policy](https://policies.google.com/privacy).
