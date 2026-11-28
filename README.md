# Switchboard

Switchboard is a proposed open-source hub for connecting personal messaging inboxes to AI assistants. Pair an inbox once, then authorize each assistant to read or send messages on your behalf. Removing an assistant should leave your other connections intact.

**Project status:** contract design. The repository contains the proposed interfaces and example manifests. Pairing, deployment, and assistant integrations are still to be implemented.

## Roadmap

| Phase | Inboxes | Assistants |
| --- | --- | --- |
| 1 | WhatsApp | Claude Duet |
| 2 | Add Google Messages for web | Claude Duet |
| 3 | Both inboxes | Add OpenAI dots |

After phase 3, pause and reassess. Each integration has to work end to end in its named assistant before it is called supported. Switchboard is an independent project.

## How the pieces fit

An **inbox adapter** maintains a paired messaging session and implements operations such as search or send. An **assistant adapter** describes how a client discovers those operations and authorizes access. Compatible assistants can use the same remote MCP endpoint. The **hub** owns user identity, grants, routing, and revocation.

Read and Write are independent permissions on each inbox. Phase 1 aims to support both. Delete requires a separately specified capability and an explicit grant before it can ship. The project accepts no product telemetry, including from adapters.

Start with the [adapter protocol](contracts/protocol.md), the [manifest schema](contracts/manifest.schema.json), and the [message operation schemas](contracts/tools.schema.json). The [example manifests](contracts/examples/) describe phase 1 design targets.

Released under the [MIT license](LICENSE).
