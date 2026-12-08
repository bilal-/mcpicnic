# Run a personal MCPicnic hub

This single-owner deployment gives you the same OAuth and MCP runtime as the hosted pilot. It includes a small operator console for QR pairing, consent and revocation. The operator signs in with a random key. The hosted pilot has its own Google sign-in and member website.

## 1. Start the WhatsApp adapter

Follow the [Go adapter guide](../../adapters/whatsapp/README.md). Use a persistent encrypted volume and keep the service on loopback. Route an HTTPS hostname to it through a tunnel or reverse proxy. The service requires a random bearer secret of at least 32 bytes. Set the same value on the Worker in step 3. Keep the adapter hostname separate from your MCP server hostname.

## 2. Prepare the Worker and database

From `deploy/reference`, use Node.js 22 or later, npm and an account with Cloudflare Workers and D1 enabled.

```sh
npm ci
npm test
npm run build
cp wrangler.example.jsonc wrangler.jsonc
npx wrangler login
npx wrangler d1 create my-mcp-hub
```

In your private copy of `wrangler.jsonc`, keep the `AUTH` binding and set `database_id` to the ID Wrangler returned. Set the Worker name, `HUB_ORIGIN` to the public HTTPS Worker origin and `WHATSAPP_ADAPTER_ORIGIN` to the HTTPS adapter origin. If you choose a different D1 database name, update both the configuration and the migration command below. The build stages the owner and hub migrations in `dist-migrations/`. Origins have no trailing slash or path. The example uses a workers.dev hostname; a custom domain also works. Use a separate database and adapter state for each deployment. Keep both secrets out of this file. Keep the `HUB_RATE_LIMIT` binding. It limits anonymous OAuth and operator sign-in requests to 30 a minute per client IP and endpoint. If another Worker in your account already uses namespace `1001`, choose a different integer.

```sh
npx wrangler d1 migrations apply my-mcp-hub --remote
```

## 3. Set secrets and deploy

Generate an independent **64-character lowercase hex** operator key with a password manager or `openssl rand -hex 32`. Store it in your password manager. Wrangler prompts for each value.

```sh
npx wrangler secret put OWNER_KEY
npx wrangler secret put WHATSAPP_ADAPTER_TOKEN
npx wrangler deploy
```

To relay upstream MCP servers such as Linear (see [contracts/upstream.md](../../contracts/upstream.md)), also set `UPSTREAM_TOKEN_KEY` to another independent 64-character lowercase hex key. It encrypts the members' upstream tokens; losing it means every upstream account must be linked again. Without it the upstream routes return 404.

```sh
npx wrangler secret put UPSTREAM_TOKEN_KEY
```

Visit the Worker origin, sign in with your operator key, name the account and scan the QR code with WhatsApp. Open Claude’s custom connectors and enter `https://YOUR-HOST/mcp`. Select Connect, then choose accounts and actions in your operator console. The server validates Claude’s callback and uses PKCE. Keep your operator key and adapter bearer on your own infrastructure. Claude obtains its own revocable access token.

## Verify and operate

- Check the two services separately. An anonymous request to the adapter’s `/healthz` returns 401. The same request from the trusted gateway with the adapter bearer returns 204. At the Worker origin, an unauthenticated `POST /mcp` returns 401 and a `WWW-Authenticate` header pointing to `/.well-known/oauth-protected-resource/mcp`. Completing Claude authorization and listing the paired account checks the full route.
- Ask Claude which accounts it can access. To try sending, select your own “Message yourself” conversation explicitly. Only select read/send when you intend to grant the corresponding capability.
- A lost refresh response may require reconnecting. Concurrent exchanges that see the same current token have one winner. Reusing a spent token later invalidates its authorization. Restart from Connect in Claude to issue a new grant.
- Before scanning a new QR, choose whether to keep the delivered chat list and searchable text. Both start off. Turning on searchable text preselects 30 days and also offers 7 days. Existing connections keep their pairing choice. Use **Turn off and erase pairing history** to remove that import while keeping the account linked.
- Use **Revoke access** to end one assistant authorization. Use **Unlink** to remove the WhatsApp session and its local account data. If the provider cannot confirm the unlink, remove the linked device in WhatsApp.
- The operator session expires after eight hours. Rotating the operator key prevents future sign-ins with the old key. To invalidate existing operator sessions too, delete the rows in `owner_sessions`. Assistant tokens have their own revocation lifecycle.
- Treat D1 and the WhatsApp volume as private. For the current text history bounds, device behavior and deletion details, see the [adapter guide](../../adapters/whatsapp/README.md) and [privacy statement](../../PRIVACY.md).

Under **Assistants**, use **Edit permissions** beside a shared account to change allowed actions. Clearing all permissions hides that account from the assistant. **Revoke access** ends the entire grant.
