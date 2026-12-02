# MCPicnic (Model Context Picnic)

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="brand-kit/raster/social/mcpicnic-readme-header-dark@2x.png">
  <img src="brand-kit/raster/social/mcpicnic-readme-header-light@2x.png" alt="MCPicnic" width="960">
</picture>

MCPicnic is an open-source hub for connecting assistants to your apps through one Model Context Protocol (MCP) endpoint. Pair an app account once, then choose which accounts and actions each assistant can access. In **Assistant access**, you can edit permissions for each shared account or revoke an assistant while keeping the app paired.

## Try WhatsApp with Claude

The hosted pilot supports personal WhatsApp accounts and Claude. Access is invite-only and uses Google sign-in. You can link more than one WhatsApp number. [Request an invitation](https://mcpicnic.com/) or follow the [tester guide](https://mcpicnic.com/guide).

1. Sign in to [Your connections](https://mcpicnic.com/connections). Name the WhatsApp account and scan the QR code from **Linked devices** on your phone.
2. In Claude, add `https://mcpicnic.com/mcp` as a custom connector and choose **Connect**. Approve the account and permissions you want Claude to use. **Read only** is a good starting point to try the examples below.
3. Ask Claude, “Which WhatsApp accounts can you see, and what can you do with each?” You can then ask for WhatsApp directly.

| Try asking Claude | What to expect |
| --- | --- |
| “Read my recent WhatsApp messages with [contact], then show me the three before those.” | Claude can find the named contact, request that direct chat from the phone, and page back from an available message. WhatsApp decides which history it supplies. |
| “Find the image in [chat] and open it.” | With message-item and media access, Claude can retrieve an available attachment up to 1 MiB. For an older file, it may need phone-history access as well. A link to a private document still requires access to the service hosting it. |
| “Show me my WhatsApp groups.” | The group directory can return joined groups even when the phone has supplied only part of your message history. |

**What gets saved?** Before scanning, you can opt in to saving the chat list and eligible texts WhatsApp supplies during pairing. Both choices start off. Enabling searchable text preselects 30 days from each message’s original date, with a 7-day option. Searching or reading the recent index starts a separate 7-day index of eligible new texts. You can erase the pairing import from **Your connections**. [Privacy and retention](PRIVACY.md)

**What has worked on a real account?** Claude retrieved older direct and group texts, paged backward in a named direct chat, and downloaded a group image. Coverage varies by chat and feature. An empty result can mean the linked device lacks usable history. [WhatsApp capabilities, limits and pilot results](contracts/whatsapp.md#pilot-verification)

## Self-host

The [single-owner deployment guide](deploy/reference/README.md) runs the open-source MCP hub on a Cloudflare Worker with D1. A small Go service maintains the WhatsApp connections on your server. You get QR pairing, assistant authorization and revocation without the hosted member website.

| Component | What it owns |
| --- | --- |
| [Hub](hub/) | MCP discovery, OAuth, per-assistant grants, tool routing and enforcement on every call |
| [WhatsApp adapter](adapters/whatsapp/README.md) | Linked devices, local text history, connection state and idempotent sends |
| [Reference deployment](deploy/reference/) | Operator sign-in, consent, account management and deployment configuration |
| [Contracts](contracts/protocol.md) | App and assistant manifests, capabilities, tool input/output schemas and compatibility rules |

## Contributing an integration

An app adapter manages a real account and implements operations with explicit capabilities. An assistant integration declares the operations it can expose and how to authorize its client. The hub maps each assistant authorization to specific app connections. New permissions start ungranted. If an official integration supersedes a plugin, users authorize the replacement before retiring their old connection.

Follow the [contributor guide](CONTRIBUTING.md) for registration, routing and acceptance tests. Start with the [app and assistant examples](contracts/examples/), [manifest schema](contracts/manifest.schema.json) and [tool schemas](contracts/tools.schema.json). Run the contract checks and the adapter tests from the repository root.

```sh
uv run contracts/check.py
(cd adapters/whatsapp && go test -race ./... && go vet ./...)
(cd deploy/reference && npm ci && npm run build && npm test)
```

## Roadmap

| Phase | App connections | Assistants |
| --- | --- | --- |
| 1 · Invite-only pilot | WhatsApp | Claude web custom connector |
| 2 · Planned | WhatsApp and Google Messages for web | Claude |
| 3 · Planned | Both messaging apps | Claude and Codex |

The code is [MIT licensed](LICENSE). The [brand policy](TRADEMARKS.md) covers the project name and visual assets.
