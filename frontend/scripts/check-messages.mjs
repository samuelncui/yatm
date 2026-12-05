import console from "node:console";
import { execFileSync } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import process from "node:process";
import { fileURLToPath } from "node:url";
import { resolve } from "node:path";

const catalogs = { en: "src/locales/en/messages.po", "zh-CN": "src/locales/zh-CN/messages.po" };

/** The id and translation of every entry, without the header. */
function entries(po) {
  const text = (quoted) =>
    quoted
      .split("\n")
      .filter(Boolean)
      .map((line) => JSON.parse(line))
      .join("");
  const found = [];
  for (const block of po.split(/\n\n+/)) {
    const id = block.match(/^msgid ((?:".*"\n?)+)/m)?.[1];
    const str = block.match(/^msgstr ((?:".*"\n?)+)/m)?.[1];
    if (id !== undefined && str !== undefined && text(id) !== "") found.push({ id: text(id), str: text(str) });
  }
  return found;
}

/** Entries whose translation is empty. */
export const untranslated = (po) =>
  entries(po)
    .filter((entry) => entry.str === "")
    .map((entry) => entry.id);

// The ICU arguments of a message: `{name}` and `{name, plural|select|selectordinal, ...}` at any depth.
// Branch keys and bodies are text, so `one {file}` is not an argument. A translation that drops an
// argument, or flattens a plural into plain text, shows a literal "#" or loses the value.
const argumentsOf = (message) => {
  const found = new Set();
  // Reads text up to the unmatched "}" that closes the enclosing body and returns the index after it.
  const body = (at) => {
    while (at < message.length && message[at] !== "}") {
      if (message[at] !== "{") {
        at++;
        continue;
      }
      const head = /\{\s*(\w+)\s*(?:(\})|,\s*(\w+)\s*(?:,|\}))/y;
      head.lastIndex = at;
      const match = head.exec(message);
      if (!match) {
        at++;
        continue;
      }
      const kind = match[2] ? "value" : match[3];
      found.add(`${match[1]}:${kind}`);
      at = head.lastIndex;
      if (match[2] || message[at - 1] === "}") continue;
      const branched = kind === "plural" || kind === "select" || kind === "selectordinal";
      while (at < message.length && message[at] !== "}") {
        if (message[at] !== "{") {
          at++;
          continue;
        }
        at = branched ? body(at + 1) : at + 1;
      }
      at++;
    }
    return at + 1;
  };
  body(0);
  return [...found].sort().join(" ");
};

/** Translated entries whose ICU arguments differ from their source text. */
export const mismatchedArguments = (po) =>
  entries(po)
    .filter((entry) => entry.str !== "" && argumentsOf(entry.str) !== argumentsOf(entry.id))
    .map((entry) => entry.id);

/** The creation timestamp changes on every extraction and is not content. */
export const withoutTimestamp = (po) => po.replace(/^"POT-Creation-Date:.*\n/m, "");

export function checkMessages(root) {
  const read = (locale) => readFileSync(resolve(root, catalogs[locale]), "utf8");
  const before = Object.fromEntries(Object.keys(catalogs).map((locale) => [locale, read(locale)]));
  execFileSync("pnpm", ["exec", "lingui", "extract", "--clean"], { cwd: root, stdio: "pipe" });
  const errors = [];
  for (const locale of Object.keys(catalogs)) {
    const after = read(locale);
    if (withoutTimestamp(after) !== withoutTimestamp(before[locale])) {
      errors.push(`${catalogs[locale]} is out of date with the source text; run "pnpm i18n:extract" and commit the result.`);
    }
    // Leave the working tree as found: this check reports, it does not rewrite.
    writeFileSync(resolve(root, catalogs[locale]), before[locale]);
  }
  for (const message of untranslated(before["zh-CN"])) errors.push(`zh-CN has no translation for: ${message}`);
  for (const message of mismatchedArguments(before["zh-CN"])) errors.push(`zh-CN translation changes the arguments of: ${message}`);
  return errors;
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const errors = checkMessages(resolve(fileURLToPath(import.meta.url), "../.."));
  if (errors.length) {
    console.error(errors.join("\n"));
    process.exit(1);
  }
}
