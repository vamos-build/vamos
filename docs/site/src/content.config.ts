import { defineCollection } from "astro:content";
import { glob } from "astro/loaders";
import { docsSchema } from "@astrojs/starlight/schema";
import { idOf, sections } from "../links.mjs";

// The pages are the Markdown files of each section's directory of docs/, which stay readable on GitHub;
// a README is its directory's index page.
export const collections = {
  docs: defineCollection({
    loader: glob({
      base: "..",
      pattern: sections.map(({ dir }) => `${dir}/**/*.md`),
      generateId: ({ entry }) => idOf(entry),
    }),
    schema: docsSchema(),
  }),
};
