# Run a personal MCPicnic hub

This single-owner deployment gives you the same OAuth and MCP runtime as the hosted pilot. It includes a small operator console for QR pairing, consent and revocation. The operator signs in with a random key. The hosted pilot has its own Google sign-in and member website.

## 1. Start the WhatsApp adapter

Follow the [Go adapter guide](../../adapters/whatsapp/README.md). Use a persistent encrypted volume and keep the service on loopback. Route an HTTPS hostname to it through a tunnel or reverse proxy. The service requires a random bearer secret of at least 32 bytes. Set the same value on the Worker in step 3. Keep the adapter hostname separate from your MCP server hostname.

## 2. Prepare the Worker and database

From `deploy/reference`, use Node.js 22 or later, npm and an account with Cloudflare Workers and D1 enabled.

```sh
npm ci
npm run build
cp wrangler.example.jsonc wrangler.jsonc
npx wrangler login
npx wrangler d1 create my-mcp-hub
```

In your private copy of `wrangler.jsonc`, set the D1 database ID, the Worker name, the public HTTPS origin for the Worker and the HTTPS adapter origin. Origins have no trailing slash or path. The example uses a workers.dev hostname; a custom domain also works. Use a separate database and adapter state for each deployment. Keep both secrets out of this file.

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

Visit the Worker origin, sign in with your operator key, name the account and scan the QR code with WhatsApp. Open Claude’s custom connectors and enter `https://YOUR-HOST/mcp`. Select Connect, then choose accounts and actions in your operator console. The server validates Claude’s callback and uses PKCE. Keep your operator key and adapter bearer on your own infrastructure. Claude obtains its own revocable access token.

## Verify and operate

- With no credential, `POST /mcp` returns 401 and a protected-resource metadata URL. Try the full connection using a real Claude connector.
- Ask Claude which accounts it can access. To try sending, select your own “Message yourself” conversation explicitly. Only select read/send when you intend to grant the corresponding capability.
- A lost refresh response may require reconnecting. Concurrent exchanges that see the same current token have one winner. Reusing a spent token later invalidates its authorization. Restart from Connect in Claude to issue a new grant.
- Before scanning a new QR, choose whether to keep the delivered chat list and searchable text. Both start off. Turning on searchable text preselects 30 days and also offers 7 days. Existing connections keep their pairing choice. Use **Turn off and erase pairing history** to remove that import while keeping the account linked.
- Use **Revoke access** to end one assistant authorization. Use **Unlink** to remove the WhatsApp session and its local account data. If the provider cannot confirm the unlink, remove the linked device in WhatsApp.
- The operator session expires after eight hours. Rotating the operator key prevents future sign-ins with the old key. To invalidate existing operator sessions too, delete the rows in `owner_sessions`. Assistant tokens have their own revocation lifecycle.
- Treat D1 and the WhatsApp volume as private. For the current text history bounds, device behavior and deletion details, see the [adapter guide](../../adapters/whatsapp/README.md) and [privacy statement](../../PRIVACY.md).
