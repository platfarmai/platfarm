import { defineConfig } from "vite";
import vue from "@vitejs/plugin-vue";

export default defineConfig({
  base: "/api/notify/console/",
  plugins: [
    vue({
      template: {
        compilerOptions: {
          isCustomElement: (tag) => tag.startsWith("pf-"),
        },
      },
    }),
  ],
  build: {
    outDir: "dist",
    manifest: true,
    emptyOutDir: true,
    rollupOptions: {
      input: "src/main.js",
    },
  },
});
