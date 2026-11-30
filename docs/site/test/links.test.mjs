import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { after, test } from "node:test";
import { idOf, resolveMarkdownLinks, sectionOf, sections } from "../links.mjs";

const repo = mkdtempSync(path.join(tmpdir(), "links-"));
after(() => rmSync(repo, { recursive: true, force: true }));
const docs = path.join(repo, "docs");
const pages = path.join(docs, "user");
const developer = path.join(docs, "developer");
mkdirSync(path.join(pages, "reference"), { recursive: true });
mkdirSync(developer);
mkdirSync(path.join(repo, "internal/sched"), { recursive: true });
for (const file of ["README.md", "fundamentals.md", "reference/cli.md"]) writeFileSync(path.join(pages, file), "");
for (const file of ["README.md", "storage.md"]) writeFileSync(path.join(developer, file), "");
for (const file of ["main.go", "AGENTS.md", "internal/sched/doc.go"]) writeFileSync(path.join(repo, file), "");
const from = path.join(pages, "fundamentals.md");
/**
 * @param {string} source
 * @param {string} [file]
 */
const resolve = (source, file = from) => resolveMarkdownLinks(source, file, { docs, repo });
const github = "https://github.com/vamos-build/vamos";

test("links to pages go to their Markdown", () => {
  assert.equal(
    resolve("See [the CLI](reference/cli.md#flags) and [home](README.md)."),
    "See [the CLI](/reference/cli.md#flags) and [home](/index.md).",
  );
});

test("a relative link to a file that is not a page throws", () => {
  assert.throws(
    () => resolve("[main](../../main.go)"),
    /link to \.\.\/\.\.\/main\.go, which is not a page; use its GitHub URL/,
  );
  assert.throws(() => resolve("[ref](reference/)"), /link to reference\/, which is not a page/);
});

test("absolute and external links are left alone", () => {
  const source = "[a](https://x.dev/missing.md) [b](/missing.md) [c](#missing)";
  assert.equal(resolve(source), source);
});

test("titled, angle-bracketed and reference links are resolved", () => {
  assert.equal(
    resolve('[a](reference/cli.md "The CLI") [b](<reference/cli.md>) [c][cli]\n\n[cli]: reference/cli.md "CLI"\n'),
    '[a](/reference/cli.md "The CLI") [b](/reference/cli.md) [c][cli]\n\n[cli]: /reference/cli.md "CLI"\n',
  );
});

test("links in code are not links", () => {
  const source = [
    "Write `[example](missing.md)` inline.",
    "",
    "````md",
    "```",
    "[example](missing.md)",
    "```",
    "[example](missing.md)",
    "````",
    "",
    "    [example](missing.md)",
    "",
  ].join("\n");
  assert.equal(resolve(source), source);
});

test("a link label holding code or brackets keeps its text", () => {
  assert.equal(resolve("[`a](b)` \\] text](reference/cli.md)"), "[`a](b)` \\] text](/reference/cli.md)");
});

test("a link to a missing file throws", () => {
  assert.throws(() => resolve("[gone](gone.md)"), /link to missing file gone\.md/);
});

test("a query and every fragment are kept", () => {
  assert.equal(
    resolve("[a](reference/cli.md?plain=1#L3) [b](reference/cli.md#one#two)"),
    "[a](/reference/cli.md?plain=1#L3) [b](/reference/cli.md#one#two)",
  );
});

test("a link to a directory goes to its README's page", () => {
  assert.equal(resolve("[home](./)"), "[home](/index.md)");
});

test("a malformed link throws, naming the file and the link", () => {
  assert.throws(() => resolve("[bad](%FF.md)"), /docs\/user\/fundamentals\.md: malformed link %FF\.md/);
});

test("a link of only a query goes to its own page", () => {
  assert.equal(resolve("[same](?plain=1#x)"), "[same](/fundamentals.md?plain=1#x)");
});

test("links between the user guide and the design documents go to their pages", () => {
  assert.equal(resolve("[storage](../developer/storage.md#pins)"), "[storage](/developer/storage.md#pins)");
  assert.equal(resolve("[design](../developer/)"), "[design](/developer.md)");
  assert.equal(resolve("[guide](../user/README.md)", path.join(developer, "README.md")), "[guide](/index.md)");
});

test("a design document's link to another file of the repository goes to its GitHub URL", () => {
  const file = path.join(developer, "storage.md");
  assert.equal(
    resolve("[sched](../../internal/sched/doc.go#L1) [internal](../../internal/) [agents](../../AGENTS.md)", file),
    `[sched](${github}/blob/main/internal/sched/doc.go#L1) [internal](${github}/tree/main/internal) ` +
      `[agents](${github}/blob/main/AGENTS.md)`,
  );
  assert.throws(() => resolve("[gone](../../gone.go)", file), /link to missing file \.\.\/\.\.\/gone\.go/);
});

test("a README takes its directory's id, as Starlight gives an index page, but the root's is index", () => {
  assert.equal(idOf("user/README.md"), "index");
  assert.equal(idOf("user/install/README.md"), "install");
  assert.equal(idOf("developer/README.md"), "developer");
  assert.equal(idOf("developer/storage.md"), "developer/storage");
  assert.equal(idOf("other/page.md"), undefined);
});

test("a page belongs to the section it is under, or whose index it is", () => {
  const [user, developer] = sections;
  assert.equal(sectionOf("index"), user);
  assert.equal(sectionOf("install"), user);
  assert.equal(sectionOf("developer"), developer);
  assert.equal(sectionOf("developer/storage"), developer);
  // A user guide page whose name only starts with the section's directory's.
  assert.equal(sectionOf("developers"), user);
});
