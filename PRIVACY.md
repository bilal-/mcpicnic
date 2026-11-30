# MCPicnic privacy

MCPicnic is an open-source project with an invite-only pilot. This page covers requests to join the pilot and how the project handles access to connected tools.

## Requesting an invitation

Google Forms collects the email address of the Google account you confirm when submitting the form. You can optionally tell us which products you want to connect. We use your response to review your request and contact you about pilot access. The account you choose is the one you will use to sign in to the pilot.

You can ask us to withdraw your request or delete your response through [the project maintainer’s contact form](https://bilal.sh/#contact). Include the email you used for the request so we can locate it. Please keep email addresses and private messages out of public GitHub issues.

## Connecting a tool

Pairing links a tool to MCPicnic. A separate grant controls which actions an assistant can take. For example, when an authorized assistant searches WhatsApp, the search goes to the connector and matching message excerpts may be returned to that assistant. Consider the contents of those excerpts when granting access. Your messaging provider and assistant handle data they receive under their own privacy policies.

The WhatsApp adapter keeps each account’s label and linked-device credentials so it can reconnect after a restart. You can unlink each account independently. If WhatsApp cannot confirm the unlink, remove the device under **Linked devices** on your phone. The pairing code is shown only to the signed-in owner and is drawn in the browser.

Before scanning, the hosted pairing form previews the name WhatsApp will receive for the linked device. If you leave the email option selected, MCPicnic includes your verified sign-in email in that name, for example `MCPicnic (you@example.org)`. Clear the checkbox to send only `MCPicnic`. WhatsApp can display the name in **Linked devices**. MCPicnic does not save the email in the adapter’s connection record.

WhatsApp receives linked-device traffic when you pair. The library we use also sends WhatsApp a time-derived session identifier after a successful pairing. That notice contains no message text or search history. The [adapter documentation](adapters/whatsapp/README.md) describes this provider behavior.

## Telemetry

MCPicnic and its plugins must collect no product telemetry. This includes analytics, message-search histories, tool-call histories, and automatic crash uploads. Pairing state and permission grants serve a different purpose: they let the connector stay paired and enforce the access you chose. The [adapter protocol](contracts/protocol.md) describes those requirements.

Google hosts the invite form. Its handling of account and form data is covered by [Google’s privacy policy](https://policies.google.com/privacy).
