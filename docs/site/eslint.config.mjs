// @ts-check
import js from "@eslint/js";
import astro from "eslint-plugin-astro";
import { defineConfig, globalIgnores } from "eslint/config";
import globals from "globals";
import tseslint from "typescript-eslint";

export default defineConfig(
  globalIgnores(["dist/", ".astro/", ".wrangler/"]),
  js.configs.recommended,
  tseslint.configs.recommended,
  astro.configs.recommended,
  // The build, its plugins and the tests run in Node.js, as do the components' frontmatter.
  { ignores: ["worker.mjs", "src/diagram-zoom.ts"], languageOptions: { globals: globals.node } },
  // The diagram dialog and the components' scripts run in the browser.
  { files: ["src/diagram-zoom.ts", "**/*.astro"], languageOptions: { globals: globals.browser } },
  // The Worker runs in workerd, which has the web platform's globals but not Node.js's.
  { files: ["worker.mjs"], languageOptions: { globals: globals.serviceworker } },
);
