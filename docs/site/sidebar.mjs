import { htmlPath, sections } from "./links.mjs";

/**
 * A page by its slug, a link, or a group of items, as Starlight's sidebar configuration takes them.
 * @typedef {string | { label: string, link: string } | { label: string, items: SidebarItem[], collapsed?: boolean }} SidebarItem
 */

/**
 * Each guide's sidebar, by its section's directory.
 * @type {Record<string, SidebarItem[]>}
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
  developer: [
    { label: "Overview", link: "/developer/" },
    "developer/architecture",
    "developer/storage",
    "developer/container-builds",
    "developer/execution-protocol",
    "developer/scheduling",
    "developer/remote-execution",
    "developer/observability",
    "developer/package-layering",
    "developer/releases",
  ],
};

/** Starlight icons for the guides, by their section's directory. */
const icons = { user: "open-book", developer: "code-branch" };

/**
 * A starlight-sidebar-topics topic for each guide, named by its section's title and linking to its index.
 * Each page's sidebar shows only its own guide's items, under links to every guide.
 * The topics' items, in order, also order the pages in llms.txt.
 */
export const topics = sections.map(({ dir, title, prefix }) => ({
  label: title,
  link: htmlPath(prefix.replace(/\/$/, "")),
  icon: icons[/** @type {keyof typeof icons} */ (dir)],
  items: guides[dir],
}));

/** The slugs of the sidebar's pages, in order, with "" for the index. */
export const pageOrder = topics
  .flatMap(({ items }) => items)
  .flatMap(
    /**
     * @param {SidebarItem} item
     * @returns {string[]}
     */
    function slugs(item) {
      if (typeof item === "string") return [item];
      if ("items" in item) return item.items.flatMap(slugs);
      return [item.link.replace(/^\/|\/$/g, "")];
    },
  );
