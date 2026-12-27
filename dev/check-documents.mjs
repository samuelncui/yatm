import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const repository = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const repositoryFiles = new Set(execFileSync(
  "git",
  ["ls-files", "--cached", "--others", "--exclude-standard", "-z"],
  { cwd: repository, encoding: "utf8" },
).split("\0").filter(Boolean).filter((name) => fs.existsSync(path.join(repository, name))));

const markdown = [...repositoryFiles].filter((name) => name.endsWith(".md")).sort();
const documentation = markdown.filter((name) => name.startsWith("docs/"));
const allowedDocumentation = /^(?:docs\/README\.md|docs\/(?:architecture|development|operations|release|research)\/[a-z0-9-]+\.md)$/;
const retiredDocumentationReference = /docs\/(?:history|designs|decisions|releases)\/|docs\/(?:demo|e2e-test|physical-tape-e2e|platform-changes|platform-design)\.md|docs\/operations\/(?:demo|preview-build)\.md|docs\/architecture\/(?:api-ui|states)\.md/;

for (const document of documentation) {
  assert.match(document, allowedDocumentation, `Documentation has no current owner: ${document}`);
}

for (const filename of repositoryFiles) {
  const contents = fs.readFileSync(path.join(repository, filename));
  if (contents.includes(0)) continue;
  assert(!retiredDocumentationReference.test(contents.toString("utf8")),
    `Repository content refers to retired documentation: ${filename}`);
}

const index = fs.readFileSync(path.join(repository, "docs/README.md"), "utf8");
for (const document of documentation) {
  if (document === "docs/README.md" || document.startsWith("docs/architecture/")) continue;
  const relative = path.posix.relative("docs", document);
  assert(index.includes(`](${relative})`), `Documentation is missing from docs/README.md: ${document}`);
}

const committableDirectory = (name) => [...repositoryFiles].some((file) => file.startsWith(`${name}/`));

// AGENTS.md maps every source path to the documents that govern it.
const agents = fs.readFileSync(path.join(repository, "AGENTS.md"), "utf8");
const governingSection = agents.match(/^### Governing Documents$([\s\S]*?)(?=^#{1,3} |(?![\s\S]))/m);
assert(governingSection, "AGENTS.md has no Governing Documents section");
const governedSources = [];
const governingDocuments = new Set();
const governingRows = governingSection[1].split("\n").filter((line) => line.startsWith("|")).slice(2);
assert(governingRows.length > 0, "AGENTS.md Governing Documents has no rows");
for (const row of governingRows) {
  const [, sources, documents] = row.split("|");
  const paths = [...sources.matchAll(/`([^`]+)`/g)].map((match) => match[1]);
  assert(paths.length > 0, `AGENTS.md Governing Documents row names no source path: ${row}`);
  for (const source of paths) {
    assert(source.endsWith("/") ? committableDirectory(source.slice(0, -1)) : repositoryFiles.has(source),
      `AGENTS.md Governing Documents names a missing source path: ${source}`);
    governedSources.push(source);
  }
  for (const [, href] of documents.matchAll(/\]\(([^)#\s]+)/g)) governingDocuments.add(path.posix.normalize(href));
}
for (const document of documentation.filter((name) => name.startsWith("docs/architecture/"))) {
  assert(governingDocuments.has(document), `Architecture document is missing from AGENTS.md Governing Documents: ${document}`);
}
// Documents follow the documentation rules; licenses, editor settings and dotfiles govern nothing.
const ungoverned = (file) => file.endsWith(".md") || path.posix.basename(file).startsWith(".")
  || /^(?:docs|licenses|\.vscode)\//.test(file) || ["LICENSE", "THIRD_PARTY_NOTICES"].includes(file);
for (const file of repositoryFiles) {
  if (ungoverned(file)) continue;
  assert(governedSources.some((source) => source.endsWith("/") ? file.startsWith(source) : file === source),
    `No AGENTS.md Governing Documents row covers: ${file}`);
}
const localLink = /!?\[[^\]]*\]\(([^\s)]+)(?:\s+[^)]*)?\)/g;
const anchorCache = new Map();
const markdownAnchors = (document) => {
  if (anchorCache.has(document)) return anchorCache.get(document);
  const anchors = new Set();
  const occurrences = new Map();
  const text = fs.readFileSync(path.join(repository, document), "utf8");
  for (const match of text.matchAll(/^#{1,6}\s+(.+?)\s*#*\s*$/gm)) {
    const base = match[1]
      .replace(/<[^>]*>/g, "")
      .replace(/!?\[([^\]]+)\]\([^)]+\)/g, "$1")
      .replace(/[`*_~]/g, "")
      .trim()
      .toLowerCase()
      .replace(/[^\p{L}\p{N}\-_ ]/gu, "")
      .replace(/ /g, "-");
    const seen = occurrences.get(base) ?? 0;
    occurrences.set(base, seen + 1);
    anchors.add(seen === 0 ? base : `${base}-${seen}`);
  }
  anchorCache.set(document, anchors);
  return anchors;
};
for (const document of markdown) {
  const text = fs.readFileSync(path.join(repository, document), "utf8");
  assert(!/(?:^|[\s`'"(])\.local(?:\/|\b)/m.test(text), `Repository document refers to private workspace material: ${document}`);

  // An interactive zsh runs a pasted comment as a command. Users paste from these documents; a block that starts
  // with #! is a script file.
  const pasted = document === "README.md" || document.startsWith("docs/operations/");
  for (const [, block] of !pasted ? [] : text.matchAll(/^[ \t]*```(?:shell|bash|sh)\n([\s\S]*?)^[ \t]*```/gm)) {
    assert(/^\s*#!/.test(block) || !/(?:^|\s)#(?:\s|$)/m.test(block), `Repository document has a comment in a command to paste: ${document}\n${block}`);
  }

  for (const match of text.matchAll(localLink)) {
    const href = match[1].replace(/^<|>$/g, "");
    if (/^(?:[a-z][a-z0-9+.-]*:|\/\/)/i.test(href)) continue;
    assert(!path.isAbsolute(href), `Repository document uses a machine-local path: ${document} -> ${href}`);

    let filename;
    let fragment;
    try {
      const separator = href.indexOf("#");
      filename = decodeURIComponent(separator === -1 ? href : href.slice(0, separator));
      fragment = separator === -1 ? "" : decodeURIComponent(href.slice(separator + 1));
    } catch {
      assert.fail(`Repository document has an invalid encoded link: ${document} -> ${href}`);
    }
    const target = filename
      ? path.posix.normalize(path.posix.join(path.posix.dirname(document), filename))
      : document;
    assert(!target.startsWith("../"), `Repository document links outside the repository: ${document} -> ${href}`);
    assert(repositoryFiles.has(target) || committableDirectory(target),
      `Repository document links to a missing or ignored file: ${document} -> ${href}`);
    if (fragment && target.endsWith(".md")) {
      assert(markdownAnchors(target).has(fragment),
        `Repository document links to a missing heading: ${document} -> ${href}`);
    }
  }
}

console.log(`Validated ${markdown.length} repository Markdown files and ${documentation.length} indexed documents.`);
