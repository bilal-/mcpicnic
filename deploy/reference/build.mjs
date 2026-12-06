import { cp, mkdir, copyFile, readdir } from 'node:fs/promises';
await mkdir('dist', { recursive: true });
await cp('../../ui', 'dist', { recursive: true });
await cp('assets', 'dist', { recursive: true });
await copyFile('node_modules/qrcode-generator/dist/qrcode.mjs', 'dist/qrcode.mjs');

await cp('migrations', 'dist-migrations', { recursive: true });
// Stage every hub migration beside the owner migrations so `wrangler d1 migrations apply` sees new ones.
for (const name of await readdir('../../hub/migrations'))
  if (name.endsWith('.sql')) await copyFile('../../hub/migrations/' + name, 'dist-migrations/' + name);
