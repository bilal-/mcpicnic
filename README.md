# MCPicnic (Model Context Picnic)

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="brand-kit/raster/social/mcpicnic-readme-header-dark@2x.png">
  <img src="brand-kit/raster/social/mcpicnic-readme-header-light@2x.png" alt="MCPicnic" width="960">
</picture>

Connect an app account once. Choose which assistants can use it and what each one can do. MCPicnic publishes the approved tools through a single Model Context Protocol endpoint.

## Try WhatsApp with Claude

The hosted pilot accepts invited Google accounts. Open [Your connections](https://mcpicnic.com/connections), link WhatsApp from your phone, then add `https://mcpicnic.com/mcp` as a custom connector in Claude. Approve the accounts and actions you want to share. The [tester guide](https://mcpicnic.com/guide) walks through your first self-chat test and revocation.

You can link multiple WhatsApp numbers, use independent read and send grants, list available conversations, search recent text, read a thread and send a text message. For group and community membership, known contacts, receipts, and the limits of chat history, see the [WhatsApp coverage contract](contracts/whatsapp.md). Search coverage is partial. MCPicnic does not collect product telemetry. See [privacy and retention](PRIVACY.md) before pairing. MCPicnic is an independent project and uses an unofficial WhatsApp linked-device library.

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
(cd adapters/whatsapp && go test -race ./...)
```

## Roadmap

| Phase | App connections | Assistants |
| --- | --- | --- |
| 1 · Invite-only pilot | WhatsApp | Claude web custom connector |
| 2 · Planned | WhatsApp and Google Messages for web | Claude |
| 3 · Planned | Both messaging apps | Claude and Codex |

The code is [MIT licensed](LICENSE). The [brand policy](TRADEMARKS.md) covers the project name and visual assets.
