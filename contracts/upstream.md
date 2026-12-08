# Upstream MCP servers, pilot

Status: pilot design. Read-only tools from one operator-registered upstream server.

## Goal

A member connects MCPicnic once in each assistant. MCPicnic then relays calls to other remote MCP servers, such as Linear or Notion, on every account the member links. MCPicnic implements no upstream tool. It forwards each call and returns the result unchanged, within fixed limits.

Without this, a member with six accounts on one app connects six connectors in every assistant, and the model sees six copies of the same tools.

## Terms

- **Upstream app**: a remote MCP server the operator registered and reviewed, such as `linear`. Members cannot add arbitrary servers.
- **Upstream connection**: one member's linked account on an upstream app. The hub holds its OAuth tokens, encrypted.
- **Tool snapshot**: the upstream's `tools/list` result for one connection, with a SHA-256 fingerprint of each tool's input and output schema.
- **Pin**: the fingerprint a grant approved for one tool on one connection.

## Registration

The operator registers each upstream app in the hub catalog with:

- its MCP endpoint URL (HTTPS only);
- the HTTPS origins its MCP server and OAuth endpoints may use. Metadata that points anywhere else stops linking, so upstream metadata cannot direct the hub to other services;
- the exact OAuth scopes to request. The hub ignores the scopes a server advertises. Linear's pilot registration requests only `read`;
- a label and description for consent;
- a reviewed tool list. Each entry names one upstream tool and marks it `read` or `write`. The hub ignores upstream annotations such as `readOnlyHint`; the operator's marking decides. The pilot accepts only `read` entries.

Upstream tools outside the reviewed list are never published, even when the upstream adds them later.

## Capabilities

Each reviewed tool is one capability, `<app>.<tool>`, for example `linear.list_issues`. Consent shows the operator's label and description. Grants store exact capability IDs, so a tool reviewed later starts ungranted, as [protocol.md](protocol.md) requires. An assistant can be granted an upstream tool only when its manifest lists the published name, for example `linear__list_issues`.

Consent takes a fresh tool snapshot and stores the grant's pins. In the grant editor, adding a tool or choosing **Approve current tools** approves the current schemas again. Removing tools keeps the remaining pins and needs no upstream request, so a member can narrow a grant while the other app is unavailable. Every edit commits only if both the permissions and the pins are still the ones it read.

## Linking an account

1. The member starts linking an upstream app from their MCPicnic account page.
2. The hub discovers the upstream's authorization server from its protected resource metadata, as the MCP authorization specification describes. It registers itself as a client by dynamic client registration.
3. The hub sends the browser to the upstream's authorization endpoint with PKCE (S256), a `resource` parameter naming the upstream endpoint, the registered scopes, and a random `state` stored with the member's subject and a hash of a browser cookie.
4. The callback arrives by a cross-site redirect, where the member's session cookie may be absent. It checks the state, the browser cookie and the issuer (RFC 9207; required when the server says it returns one). It stores the code for two minutes and redirects to the connections page with a one-time handle for this flow.
5. That page immediately asks the hub to complete the flow named by the handle. Completion consumes the flow whoever presents it, and succeeds only for the member, and the host session when the host passes one, that started the link. So in a shared browser one member's link cannot end up holding another member's upstream account, even after a later sign-in. Separate tabs keep separate flows.
6. The hub exchanges the code, encrypts the tokens and stores the connection.

Tokens are encrypted with AES-GCM under a key derived by HKDF from the deployment secret `UPSTREAM_TOKEN_KEY` and the member's subject, so a database row read alone or copied to another member decrypts nothing. One request per connection takes a 30-second refresh lease and refreshes; concurrent requests wait for the new token version, so a rotating refresh token is spent once.

Unlinking deletes the tokens and removes the connection from every grant in one atomic batch. Releasing a result also requires the account to be linked still. Revoking the token at the upstream is deferred; the member can also remove MCPicnic in the other app's settings.

## Publishing tools

`tools/list` publishes each reviewed tool once per app, not once per account:

```json
{
  "name": "linear__list_issues",
  "inputSchema": {
    "type": "object",
    "properties": {
      "connection_id": { "type": "string" },
      "arguments": { "...": "the upstream inputSchema" }
    },
    "required": ["connection_id", "arguments"],
    "additionalProperties": false
  }
}
```

- `connection_id` selects the MCPicnic connection, as on WhatsApp tools. `list_inboxes` lists upstream connections with `adapter_id` set to the app.
- `arguments` carries the upstream input unchanged. An upstream field named `account` or `workspace` keeps its own meaning.
- The upstream input schema must have an object root. The wrapper uses JSON Schema 2020-12, the MCP default. A draft-07 schema is relayed when none of its keywords changed meaning (`items` as an array, `additionalItems`, `dependencies`, or `$ref` with sibling keywords, which draft-07 ignores); other dialects are skipped. Local references (`#/$defs/...`, `#/definitions/...`) keep working because the hub hoists those tables to the wrapper root. Any other reference, `$id`, `$anchor` or `$dynamicRef` makes the hub skip the tool.
- The upstream output schema, when present, is published unchanged.
- Names come from the grant's stored pins. When every account in the grant approved the same schema for a tool, the plain name is used. Otherwise each approved schema is published under `<app>__<tool>__<first 8 hex of fingerprint>` and accepts only the accounts that approved it, and the plain name is refused. Listing and calling derive the same names without asking other accounts.
- Names longer than 64 characters are skipped.

## Calling a tool

On `tools/call` the hub:

1. checks the bearer, grant, connection and the tool's capability, as for any tool;
2. takes a fresh upstream tool snapshot and compares the tool's fingerprint with the grant's pin. A mismatch returns `access_denied` with reason `upstream_tool_changed`, and the member re-approves the account in MCPicnic. A tool already hidden from listings for this reason still returns that explanation when called;
3. forwards `tools/call` with the arguments unchanged;
4. rechecks the bearer, the capability and the pin before release, so a result produced under a schema the member no longer approves is withheld;
5. returns `content`, `structuredContent` and `isError` from the upstream result. Upstream errors and content are relayed as the upstream sent them, unlike WhatsApp errors, which carry fixed hub messages. Results larger than 1 MiB are withheld with reason `upstream_result_too_large`.

`tools/list` uses a snapshot up to five minutes old. Every call takes a fresh one.

The hub never retries a call automatically. If the upstream refuses the token during discovery, the hub refreshes and retries discovery once. If it refuses the token during the call, the hub returns `upstream_error` and marks the token stale, so the next request refreshes first.

An upstream authorization failure that a refresh cannot fix returns `access_denied` with reason `upstream_sign_in_required`. It is never an HTTP 401, which would make the assistant sign in to MCPicnic again instead.

## Transport

A call resolves only its selected account, so a slow upstream does not delay other accounts' calls. Listing resolves every account; after a failed upstream listing the hub waits a minute before asking that server again.

The pilot opens a short upstream session for each downstream request: `initialize`, `notifications/initialized`, then the request, then `DELETE` of the session when the upstream issued one. It accepts JSON and `text/event-stream` responses in any SSE line ending, and accepts only a JSON-RPC response whose ID matches the request. The hub advertises no client capabilities, so upstreams cannot request sampling, elicitation or roots. Upstream notifications and server requests are ignored. Upstream resources and prompts are not relayed.

Holding upstream sessions open in Durable Objects is deferred until latency requires it.

## Privacy

The hub sees upstream data in memory while relaying it, because assistants require plaintext MCP results. It stores no arguments or results and logs neither.

## Deferred

- **Writes.** A grant that can read more than one account will need a one-time confirmation in the browser for every write. The confirmation shows the destination account, tool and exact arguments, and is bound to them.
- **Google.** Gmail and full Drive access are restricted scopes. The hub would need its own verified Google OAuth client, and how users bringing their own client changes this is unverified.
- **Durable upstream sessions**, rate-limit handling beyond returning the upstream's error, and binary results.

## Pilot acceptance

One reviewed Linear read tool on two Linear accounts in one assistant:

- the tool is published once;
- each call reaches the selected account;
- each account can be revoked separately;
- a call is refused after the upstream schema changes, until the member re-approves.
