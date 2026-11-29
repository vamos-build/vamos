import { defineRouteMiddleware } from "@astrojs/starlight/route-data";
import { markdownPath, sectionOf, slugOf } from "../links.mjs";

export const onRequest = defineRouteMiddleware(({ locals }) => {
  const route = locals.starlightRoute;
  const { entry, head } = route;

  // Shows only the page's own guide in the sidebar: the group labeled with its section's title.
  const guide = route.sidebar.find((item) => item.type === "group" && item.label === sectionOf(entry.id).title);
  if (guide?.type === "group") {
    route.sidebar = guide.entries;
    // Starlight links each page to the previous and next in the whole sidebar, which crosses from one guide into the
    // other at their boundary; drop those links.
    const hrefs = new Set<string>();
    const collect = (entries: typeof guide.entries) =>
      entries.forEach((item) => (item.type === "link" ? hrefs.add(item.href) : collect(item.entries)));
    collect(guide.entries);
    const { prev, next } = route.pagination;
    if (prev && !hrefs.has(prev.href)) route.pagination.prev = undefined;
    if (next && !hrefs.has(next.href)) route.pagination.next = undefined;
  }

  // Points each page at its Markdown, for an agent that reads the HTML first.
  if (entry.id === "404") return;
  head.push({ tag: "link", attrs: { rel: "alternate", type: "text/markdown", href: markdownPath(slugOf(entry.id)) } });
});
