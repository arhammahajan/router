import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'

export default defineConfig({
  plugins: [react()],
  build: {
    outDir: '../../internal/telemetry/ui/dist',
    emptyOutDir: true,
    sourcemap: false,
  },
  server: {
    port: 5174,
    proxy: {
      '/api': 'http://127.0.0.1:4001',
      '/livez': 'http://127.0.0.1:4001',
    },
  },
})
