import { defineConfig } from "vite";
import { svelte } from "@sveltejs/vite-plugin-svelte";
import { mock } from "./mock/server.ts";

// The console is served by the API on a cell (console.<domain>): its login
// only returns there. `npm run mock` shows it without a cell, on made-up data.
export default defineConfig(({ mode }) => ({
  plugins: [svelte(), ...(mode === "mock" ? [mock()] : [])],
}));
