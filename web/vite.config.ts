import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { defineConfig, type Plugin } from 'vite';
import preact from '@preact/preset-vite';

const rootDir = path.dirname(fileURLToPath(import.meta.url));

function cleanDistKeepPlaceholder(): Plugin {
  return {
    name: 'clean-dist-keep-placeholder',
    apply: 'build',
    buildStart() {
      const distDir = path.resolve(rootDir, 'dist');
      if (!fs.existsSync(distDir)) return;
      for (const entry of fs.readdirSync(distDir)) {
        if (entry === '.keep') continue;
        fs.rmSync(path.join(distDir, entry), { recursive: true, force: true });
      }
    },
  };
}

export default defineConfig({
  plugins: [preact(), cleanDistKeepPlaceholder()],
  base: './',
  build: {
    outDir: 'dist',
    emptyOutDir: false,
    sourcemap: false,
    target: 'es2022',
  },
  server: {
    host: '127.0.0.1',
    port: 5173,
    proxy: {
      // Keep changeOrigin: false so Origin matches Host for Go CrossOriginProtection.
      '/api': {
        target: 'http://127.0.0.1:4318',
        changeOrigin: false,
      },
    },
  },
});
