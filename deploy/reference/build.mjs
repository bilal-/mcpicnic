import { cp, mkdir, copyFile, readdir, rm, constants } from 'node:fs/promises';
// Rebuild from scratch so a UI or asset file removed from source is not deployed.
await rm('dist', { recursive: true, force: true });
await mkdir('dist', { recursive: true });
await cp('../../ui', 'dist', { recursive: true });
await cp('assets', 'dist', { recursive: true });
await copyFile('node_modules/qrcode-generator/dist/qrcode.mjs', 'dist/qrcode.mjs');

// Restage from scratch so rebuilds work and a removed migration cannot linger.
await rm('dist-migrations', { recursive: true, force: true });
await cp('migrations', 'dist-migrations', { recursive: true });
// Stage every hub migration beside the owner migrations so `wrangler d1 migrations apply` sees new ones.
for (const name of await readdir('../../hub/migrations'))
  if (name.endsWith('.sql'))
    // Fail rather than let a hub migration silently replace an owner migration with the same name.
    await copyFile('../../hub/migrations/' + name, 'dist-migrations/' + name, constants.COPYFILE_EXCL);
