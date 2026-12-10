import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import tailwindcss from "@tailwindcss/vite";

export default defineConfig({
  plugins: [react(), tailwindcss()],
  build: {
    rollupOptions: {
      output: {
        manualChunks(id) {
          if (!id.includes("node_modules")) return;
          // three.js：仅 HardwareTwin3D（lazy）使用；core 与上层拆分以缩小单 chunk
          if (id.includes("node_modules/three/build/three.core.js")) return "three-core";
          if (id.includes("node_modules/three/")) return "three";
          // CodeMirror 编辑器全家桶，仅 FileEditorModal（lazy）使用；按包拆细
          if (id.includes("node_modules/@lezer/")) return "lezer";
          if (id.includes("node_modules/@replit/codemirror")) return "cm-vim";
          if (id.includes("node_modules/@codemirror/")) return "codemirror";
          // xterm 终端：仅 NodeTerminalView（lazy）使用
          if (id.includes("node_modules/@xterm/")) return "xterm";
          // React 运行时（体积大且基本不变，独立 chunk 利于长期缓存）
          if (
            id.includes("node_modules/react/") ||
            id.includes("node_modules/react-dom/") ||
            id.includes("node_modules/scheduler/")
          ) {
            return "react-vendor";
          }
        },
      },
    },
  },
  server: {
    port: 5173,
    proxy: {
      "/api": {
        target: "http://127.0.0.1:8080",
        ws: true,
        changeOrigin: false,
      },
    },
  },
});