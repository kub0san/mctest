import { defineConfig } from "vitest/config";
import react from "@vitejs/plugin-react";
import wails from "@wailsio/runtime/plugins/vite";

// https://vitejs.dev/config/
export default defineConfig({
  server: {
    host: "127.0.0.1",
    port: Number(process.env.WAILS_VITE_PORT) || 9245,
    strictPort: true,
  },
  plugins: [react(), wails("./bindings")],
  // Unit tests are pure modules (fetch and WebSocket are stubbed per test), so
  // the node environment is enough; no browser globals are relied on.
  test: {
    environment: "node",
  },
});
