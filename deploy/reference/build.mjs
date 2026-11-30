import { cp, mkdir, copyFile } from 'node:fs/promises';
await mkdir('dist', { recursive: true });
await cp('../../ui', 'dist', { recursive: true });
await cp('assets', 'dist', { recursive: true });
await copyFile('node_modules/qrcode-generator/dist/qrcode.mjs', 'dist/qrcode.mjs');

await cp('migrations', 'dist-migrations', { recursive: true });
await copyFile('../../hub/migrations/0003_hub.sql', 'dist-migrations/0003_hub.sql');
