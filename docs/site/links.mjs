import { existsSync, statSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import remarkGfm from "remark-gfm";
import remarkParse from "remark-parse";
import { unified } from "unified";

export const github = "https://github.com/vamos-build/vamos";

/** @typedef {{ docs: string, repo: string }} Layout The docs directory and the repository's, as `layout` returns. */
/** @typedef {import("mdast").Link | import("mdast").Definition} LinkNode */

/**
 * The site's sections: the directory of docs/ holding a section's pages, and the path the site serves them under.
 * The user guide is served at the root, and the developer guide, the design documents, under /developer.
 * The design documents, written for contributors reading the repository, may link relatively to any file in it,
 * which the site turns into the file's GitHub URL.
 */
export const sections = [
  { dir: "user", title: "User guide", prefix: "", linksToRepo: false },
  { dir: "developer", title: "Developer guide", prefix: "developer/", linksToRepo: true },
];

/**
 * Returns the section of a file, given its path relative to docs/, or undefined if it is in none.
 * @param {string} file
 */
function sectionOfFile(file) {
  return sections.find(({ dir }) => file.startsWith(`${dir}/`));
}

/**
 * Returns the section of a page from its collection id: the one with the longest prefix that the id starts with,
 * or whose index the page is, as "developer" is the developer guide's, which `idOf` gives no trailing slash.
 * @param {string} id
 */
export function sectionOf(id) {
  return sections
    .filter(({ prefix }) => id.startsWith(prefix) || `${id}/` === prefix)
    .sort((a, b) => b.prefix.length - a.prefix.length)[0];
}

/**
 * Returns the docs directory, holding the sections, and the repository's directory, given the site's root URL.
 * @param {URL} root
 * @returns {Layout}
 */
export function layout(root) {
  return {
    docs: fileURLToPath(new URL("../", root)),
    repo: fileURLToPath(new URL("../../", root)),
  };
}

/**
 * Returns the slug of a page from its collection id: "" for the guide's index, "reference/cli" for a reference.
 * @param {string} id
 */
export function slugOf(id) {
  return id.replace(/(^|\/)index$/, "");
}

/** @param {string} slug */
export function htmlPath(slug) {
  return slug ? `/${slug}/` : "/";
}

/** @param {string} slug */
export function markdownPath(slug) {
  return `/${slug || "index"}.md`;
}

/**
 * Returns the collection id of a page from its path relative to docs/, or undefined for a file in no section:
 * "reference/cli" for user/reference/cli.md and "developer/storage" for developer/storage.md.
 * A README is its directory's index page, and takes the id Starlight's own loader would give an index.md:
 * the directory's, as "install" for user/install/README.md and "developer" for developer/README.md,
 * but "index" for the site's root, user/README.md.
 * starlight-sidebar-topics finds a guide's first page by that id.
 * @param {string} file
 * @returns {string | undefined}
 */
export function idOf(file) {
  const section = sectionOfFile(file);
  if (!section) return undefined;
  const page = file
    .slice(section.dir.length + 1)
    .replace(/\.md$/, "")
    .replace(/(^|\/)README$/, "$1index")
    .toLowerCase();
  return (section.prefix + page).replace(/\/index$/, "");
}

/**
 * Resolves a relative link written to work on GitHub, in the file `from`, into a link that works on the site.
 * A link to a page, or to a directory of a section holding a README, becomes `pagePath` of its slug,
 * keeping any query and fragment; a link of only a query or fragment is to `from` itself.
 * A link to a missing file throws, so a moved page cannot leave a broken link behind.
 * So does a link from the user guide to any other file: the guide links to those by their GitHub URL,
 * since the site is rebuilt only when docs/ changes and could not notice the file moving.
 * A design document's link to any other file of the repository becomes the file's GitHub URL.
 * @param {string} url
 * @param {string} from
 * @param {Layout} layout
 * @param {(slug: string) => string} pagePath
 */
export function resolveLink(url, from, { docs, repo }, pagePath) {
  // The pattern matches any string.
  const [, target, suffix] = /** @type {RegExpExecArray} */ (/^([^?#]*)(.*)$/s.exec(url));
  let abs;
  try {
    abs = target ? path.resolve(path.dirname(from), decodeURI(target)) : from;
  } catch {
    throw new Error(`${path.relative(repo, from)}: malformed link ${url}`);
  }
  if (!existsSync(abs)) {
    throw new Error(`${path.relative(repo, from)}: link to missing file ${target}`);
  }
  const isDirectory = statSync(abs).isDirectory();
  const page = isDirectory ? path.join(abs, "README.md") : abs;
  const id = page.endsWith(".md") && existsSync(page) ? idOf(path.relative(docs, page)) : undefined;
  if (id !== undefined) return pagePath(slugOf(id)) + suffix;
  const inRepo = path.relative(repo, abs);
  if (sectionOfFile(path.relative(docs, from))?.linksToRepo && !inRepo.startsWith("..")) {
    return `${github}/${isDirectory ? "tree" : "blob"}/main/${encodeURI(inRepo)}` + suffix;
  }
  throw new Error(`${path.relative(repo, from)}: link to ${target}, which is not a page; use its GitHub URL`);
}

/** @param {string} url */
export function isRelative(url) {
  return !/^([a-z][a-z0-9+.-]*:|#|\/)/i.test(url);
}

/**
 * Calls `fn` on each link and link definition in a Markdown tree whose URL is relative.
 * @param {import("mdast").Nodes} tree
 * @param {(node: LinkNode) => void} fn
 */
function visitRelativeLinks(tree, fn) {
  /** @param {import("mdast").Nodes} node */
  const visit = (node) => {
    if ((node.type === "link" || node.type === "definition") && isRelative(node.url)) fn(node);
    if ("children" in node) node.children.forEach(visit);
  };
  visit(tree);
}

/**
 * A remark plugin that resolves the relative links of the HTML pages.
 * @param {Layout} options
 * @returns {import("unified").Transformer<import("mdast").Root>}
 */
export function remarkRepoLinks(options) {
  return (tree, file) =>
    visitRelativeLinks(tree, (node) => {
      node.url = resolveLink(node.url, file.path, options, htmlPath);
    });
}

const parser = unified().use(remarkParse).use(remarkGfm);

/**
 * Resolves the relative links of Markdown source, so that a page links to the other pages' Markdown.
 * The source is parsed as the HTML pages are, so it finds the same links,
 * and only their destinations change, leaving the rest of the text as written.
 * @param {string} source
 * @param {string} from
 * @param {Layout} options
 */
export function resolveMarkdownLinks(source, from, options) {
  /** @type {{ start: number, end: number, url: string }[]} */
  const edits = [];
  visitRelativeLinks(parser.parse(source), (node) => {
    const [start, end] = destination(source, node);
    let url = resolveLink(node.url, from, options, markdownPath);
    if (/[\s()<>]/.test(url)) url = `<${url}>`;
    edits.push({ start, end, url });
  });
  return edits
    .sort((a, b) => b.start - a.start)
    .reduce((text, { start, end, url }) => text.slice(0, start) + url + text.slice(end), source);
}

/**
 * Returns the source offsets of the destination of a link, `[text](here "title")`, or a definition, `[label]: here`.
 * The parser gives every node its position.
 * @param {string} source
 * @param {LinkNode} node
 * @returns {[number, number]}
 */
function destination(source, node) {
  const start = node.position?.start.offset ?? 0;
  let i;
  if (node.type === "link") {
    // The label closes at the first "](" after its last child.
    i = source.indexOf("](", node.children.at(-1)?.position?.end.offset ?? start) + 2;
  } else {
    // A definition starts with its label, which the parser has already matched.
    const label = /** @type {RegExpExecArray} */ (/^\[(?:\\.|[^\\\]])*\]:/.exec(source.slice(start)));
    i = start + label[0].length;
  }
  while (/\s/.test(source[i])) i++;
  if (source[i] === "<") return [i, source.indexOf(">", i) + 1];
  let end = i;
  for (let depth = 0; end < source.length && !/\s/.test(source[end]); end++) {
    if (source[end] === "\\") end++;
    else if (source[end] === "(") depth++;
    else if (source[end] === ")" && depth-- === 0) break;
  }
  return [i, end];
}
