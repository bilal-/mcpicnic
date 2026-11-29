# MCPicnic (Model Context Picnic)

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="brand-kit/raster/social/mcpicnic-readme-header-dark@2x.png">
  <img src="brand-kit/raster/social/mcpicnic-readme-header-light@2x.png" alt="MCPicnic" width="960">
</picture>

MCPicnic is an open-source hub that connects your tools to AI assistants through the Model Context Protocol (MCP). Plugins can bring in tools that lack their own MCP server. Pair a tool once and choose what each assistant can do with it.

**Project status:** The private pilot has verified WhatsApp inbox discovery and a single approved self-message through Claude. This repository contains the adapter contracts and a [self-hostable WhatsApp pairing service](adapters/whatsapp/README.md). The service lets one user link several named accounts, check their status, and unlink each independently. Assistant access to those accounts is a separate step.

## Roadmap

| Phase | Inboxes | Assistants |
| --- | --- | --- |
| 1 | WhatsApp | Claude |
| 2 | Add Google Messages for web | Claude |
| 3 | Both inboxes | Add Codex |

After phase 3, pause and reassess. Each integration has to work end to end in its named assistant before it is called supported. MCPicnic is an independent project.

## How the pieces fit

An **inbox adapter** maintains a paired messaging session and implements operations such as search or send. An **assistant adapter** describes how a client discovers those operations and authorizes access. Compatible assistants can use the same remote MCP endpoint. The **hub** owns user identity, grants, routing, and revocation.

Permissions belong to each product and connection. Phase 1 uses the independent capabilities `messaging.read` and `messaging.send`. A future product action such as canceling a calendar event gets its own capability and consent. Adding an adapter operation never gives an existing assistant more authority. The project accepts no product telemetry, including from adapters.

Start with the [adapter protocol](contracts/protocol.md), the [manifest schema](contracts/manifest.schema.json), and the [message operation schemas](contracts/tools.schema.json). The [example manifests](contracts/examples/) describe phase 1 design targets. Run `uv run contracts/check.py` to validate the examples and capability contract cases.

The [brand kit](brand-kit/README.md) includes logos, app icons and social images.

Released under the [MIT license](LICENSE).
