import { sections } from "./links.mjs";

/**
 * Each guide's sidebar, by its section's directory.
 * A page shows only its own guide's; src/routeData.ts picks it, and src/components/Sidebar.astro switches guides.
 */
const guides = {
  user: [
    { label: "Overview", link: "/" },
    "fundamentals",
  {
    label: "Install",
    items: [
      { label: "Overview", link: "/install/" },
      "install/docker",
      "install/dockerfile-ubuntu",
      "install/dockerfile-fedora",
      "install/ubuntu",
      "install/fedora",
    ],
  },
  {
    label: "Reference",
    items: [
      {
        label: "BUILD language",
        items: [
          { label: "Overview", link: "/reference/build/" },
          "reference/build/pull",
          "reference/build/glob",
          "reference/build/task",
          "reference/build/layer",
          "reference/build/image-index",
          "reference/build/publication",
          "reference/build/steps",
          "reference/build/secrets",
          "reference/build/tool-cache",
        ],
      },
      {
        label: "CLI",
        items: [
          { label: "Overview", link: "/reference/cli/" },
          "reference/cli/build",
          "reference/cli/push",
          "reference/cli/publish",
          "reference/cli/load",
          "reference/cli/save",
          "reference/cli/export",
          "reference/cli/update",
          "reference/cli/prune",
          "reference/cli/trace",
          "reference/cli/coordinator",
          "reference/cli/worker",
          "reference/cli/flags",
          "reference/cli/registry-credentials",
          "reference/cli/output",
        ],
      },
      "reference/configuration",
      "reference/cache",
      "reference/remote",
    ],
  },
  ],
  design: [
    { label: "Overview", link: "/design/" },
    "design/architecture",
    "design/storage",
    "design/container-builds",
    "design/execution-protocol",
    "design/scheduling",
    "design/remote-execution",
    "design/observability",
    "design/package-layering",
    "design/releases",
  ],
};

/** The sidebar: a group for each guide, labeled with its section's title, which also orders the pages in llms.txt. */
export const sidebar = sections.map(({ dir, title }) => ({ label: title, items: guides[dir] }));

/** The slugs of the sidebar's pages, in order, with "" for the index. */
export const pageOrder = sidebar.flatMap(function slugs(item) {
  if (typeof item === "string") return [item];
  if (item.items) return item.items.flatMap(slugs);
  return [item.link.replace(/^\/|\/$/g, "")];
});
