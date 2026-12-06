# Add an app or assistant

A member can link several accounts for one app. Each assistant authorization can cover a different set of those accounts. The hub checks the grant on each tool call. Use the two-app, two-assistant case in the [hub tests](deploy/reference/hub.test.mjs) as a small working example of this mapping.

Start with the [adapter protocol](contracts/protocol.md) for how connections, grants, discovery and tool results fit together. The current registry ships one app (WhatsApp) and one assistant (Claude). Adding a manifest is one step in registering an integration.

## App adapters

1. Add an app manifest alongside the [existing manifests](contracts/examples/). Give the app a stable ID. Describe every capability in language a member can use to decide whether to approve it. Associate each operation with all the capabilities it requires.
2. Implement pairing, connection status, unlinking and execution in the provider adapter. Bind every connection to its owner. Keep provider credentials and native identifiers inside the adapter. If the app needs a different pairing method, extend the challenge schema and owner UI together.
3. Add the tool input and result definitions to the [public schemas](contracts/tools.schema.json). WhatsApp extensions keep their definitions in the account, history, message or feed action catalog under `contracts/`, with references from `tools.schema.json`. Add the operation to the app manifest and to each supported assistant manifest. Register the manifest, tool descriptions and handlers in the [hub catalog](hub/catalog.mjs) and [adapter transport registry](hub/adapters.mjs). Include the app’s name in discovery text so an assistant can find it when a user asks about that product.
4. Add the owner-facing setup steps and consent copy. Treat a new capability as a new decision, including when an earlier grant already covers the same connection. Provide a way to unlink the account and remove its stored state.
5. Check owner isolation, normal operation, denial of an ungranted action and revocation while another authorized connection is in use. Test retries with an interrupted provider response for actions with side effects.

## Assistant integrations

Add an assistant manifest with its supported operations and setup URL. Register its official callback address in the operator-controlled catalog. Validate the actual client’s OAuth and MCP behavior before advertising support. Multiple authorizations by the same assistant product should have independent grants.

The hosted consent UI asks the hub which actions the particular assistant can use for each account. A second app can issue the same internal account ID as the first. The hub uses an app-qualified ID when routing future providers and preserves existing WhatsApp connection IDs.

## Testing discovery and results

Use two accounts with different grants. Check that MCP `tools/list` advertises a tool once if either account can use it. Then call `list_inboxes` with `{"include_coverage":true}` and compare each account’s `permissions` and each feature’s `allowed_operations`. Call the tool directly on the account that lacks permission and verify the hub denies it.

For paginated reads, exercise empty, partial and multi-page results with synthetic data. Check the order within each source, duplicate IDs when sources overlap, and what the client sees when the provider times out. For downloads, test the bytes and MIME type in the MCP response as well as what the intended assistant can open. The [WhatsApp pilot checks](contracts/whatsapp.md#pilot-verification) distinguish handset observations from tests with fixtures.

## Running the checks

From the repository root, use `uv`, npm with Node.js 22 or later, and the Go version declared in the [adapter module](adapters/whatsapp/go.mod). The SQLite adapter tests require CGO and a C compiler. The [CI workflow](.github/workflows/ci.yml) runs the same checks, plus `gofmt`, on every pull request.

```sh
uv run contracts/check.py
(cd adapters/whatsapp && go test -race ./... && go vet ./...)
(cd deploy/reference && npm ci && npm run build && npm test)
```

Exercise the [self-hosted console](deploy/reference/README.md) and at least one real client in addition to automated tests. For reports, include the app, operation, observed result and reproduction steps using synthetic data. Leave phone numbers, message contents, QR codes, tokens and database files out of issues and pull requests.

## Retiring an adapter

Compare the replacement’s supported account types, operations and clients. Let members test it and approve fresh grants before removing an older adapter. After cutover, release provider sessions and delete the old connection’s local data. Keep retired permission IDs reserved so an upgrade cannot accidentally regain that authority.
