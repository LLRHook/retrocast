import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import tailwindcss from "@tailwindcss/vite";
import path from "path";

export default defineConfig({
  plugins: [react(), tailwindcss()],
  // Retain Vite 7's browser targets when moving to the Vite 8 toolchain.
  build: { target: ["chrome107", "edge107", "firefox104", "safari16"] },
  resolve: {
    alias: {
      "@": path.resolve(import.meta.dirname, "./src"),
    },
  },
  server: {
    proxy: {
      "/api": {
        target: process.env.RETROCAST_PROXY_URL || "https://localhost",
        changeOrigin: true,
        secure: false,
      },
      "/gateway": {
        target: process.env.RETROCAST_PROXY_URL || "https://localhost",
        ws: true,
        changeOrigin: true,
        secure: false,
      },
    },
  },
});
