# WhatsApp pairing adapter

This internal service links multiple WhatsApp devices for an authenticated MCPicnic user. Each account has its own label, private SQLite device store and connection ID. It implements pairing and connection management. Message search, reading, sending and assistant authorization belong to later work.

Build with the Go version in `go.mod`, CGO enabled, and a C compiler:

```sh
go test -race ./...
go build -trimpath -o mcpicnic-whatsapp .
```

Run a single service process with an absolute `MCPICNIC_STATE_DIR` on an encrypted volume, accessible only to its service user (mode 0700). The SQLite files contain private linked-device credentials. Encryption at rest depends on the host volume and backup configuration. Set `MCPICNIC_ADAPTER_TOKEN` to a private high-entropy bearer token of at least 32 bytes. The default address is `127.0.0.1:8788`; `MCPICNIC_LISTEN_ADDR` must specify a loopback IP. The service does not log requests, QR codes, or provider events, expose message operations, or download history archives.

The authenticated gateway supplies `Authorization: Bearer <token>` and `X-MCPicnic-Owner` (stable identity derived on the server) on every setup request. It must strip any caller-supplied copies of those headers, authenticate the browser, and protect state-changing requests against cross-site submission. Keep the adapter behind a private gateway and disable request/response body capture at each hop. QR payloads are short-lived pairing credentials. Return them only to their authenticated owner, render them locally, and never send them to an assistant.

| Method and path | Result |
| --- | --- |
| GET /healthz | 204 (bearer only) |
| POST /v1/pairings | Send JSON `{"label":"Personal"}`, optionally including `account_email` from the verified sign-in session. Returns 201 and the first QR or terminal pairing status. One pending attempt per owner. |
| GET /v1/pairings/current | Pending pairing status for the owner after a browser reload, or 204 if none is active. |
| GET /v1/pairings/{attempt_id} | Current [pairing status](../../contracts/pairing.schema.json), including fresh challenges as they rotate. |
| DELETE /v1/pairings/{attempt_id} | Ends a pending attempt and returns its terminal status. |
| GET /v1/connections | `{"connections":[{"connection_id":"…","label":"Personal","status":"ready"}]}`. Device status may also be `offline` or `needs_pairing`. |
| DELETE /v1/connections/{connection_id} | Stops the connection, removes local device state and returns 204. If WhatsApp cannot confirm remote unlink, returns 502 with `remote_unlink_unconfirmed`: remove the device in WhatsApp → Linked devices on the phone. |

For new pairings the adapter sends WhatsApp the linked-device name `MCPicnic`. If your gateway includes `account_email`, WhatsApp receives `MCPicnic (you@example.org)` and may show it on the phone under **Linked devices**. Only supply an email verified by your identity provider. Omit it if you prefer to keep it private. The adapter does not store the email in its connection record. WhatsApp controls how the phone displays the name. Existing linked devices retain their original registration.

Linked connections resume after restart. Interrupted attempts expire locally; if the process stopped during a scan or unlink, check Linked devices on the phone for the interrupted device. Terminal unsuccessful attempts remain queryable for ten minutes while the process runs. The adapter returns 404 for unknown IDs and for another owner's IDs. A second simultaneous pairing for the same owner returns 409. A caller can list connections to reconcile the outcome of a lost response.

WhatsApp receives the linked-device traffic needed to provide the service. At the pinned release, whatsmeow also sends WhatsApp a `unified_session` identifier after successful pairing. It carries an ID derived from a timestamp, with no message text or search history. Its public interval setting controls subsequent connection notices; it does not turn off the initial pairing notice. MCPicnic sends no analytics to a separate collector.
