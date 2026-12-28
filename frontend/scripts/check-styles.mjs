import console from "node:console";
import { readFileSync, readdirSync } from "node:fs";
import { dirname, join, relative, resolve } from "node:path";
import process from "node:process";
import { fileURLToPath } from "node:url";

// The scales of docs/architecture/visual-design.md, in pixels and in the theme's units of 8 px.
const pixelSteps = new Set([0, 1, 2, 4, 8, 12, 16, 24, 32]);
const unitSteps = new Set([0, 0.5, 1, 1.5, 2, 3, 4]);

/** The usual ways in which a file states a size, colour or gap itself instead of taking it from the theme and its scale. */
function scaleViolations(path, source) {
  const failures = [];
  const sheet = /\.(?:css|less)$/.test(path);
  for (const [index, text] of source.split("\n").entries()) {
    const line = text.replace(/(^|\s)\/\/.*/, "");
    const at = (message) => failures.push(`line ${index + 1}: ${message}`);
    // The dark sidebar declares its own colours once, as custom properties.
    const colour = sheet ? /#[0-9a-f]{3,8}\b|\b(?:rgb|hsl)a?\(\s*\d/i : /(?<!href=)["'`]#[0-9a-f]{3,8}["'`]|\b(?:rgb|hsl)a?\(\s*\d/i;
    if (!/^\s*--sidebar-/.test(line) && colour.test(line)) at("Take colours from the theme's palette.");
    const size = sheet ? /font-size:|\bfont:(?!\s*(?:var\(--yatm-font-|inherit))/ : /\b(?:fontSize|lineHeight)(?::\s*|=\{?)["'`]?[1-9]/;
    if (size.test(line) && !/svg|styled\(Icon\)/.test(line)) at("Take the size of a text from a typography variant of the theme.");
    if (/font-?weight(?::\s*|=\{?)["'`]?(?!400|650)\d/i.test(line)) at("Text has two weights, 400 and 650.");
    // Gaps: "7px 9px" and the numbers of a style sheet or styled() are pixels, those of sx and Stack are units.
    const gaps = sheet
      ? line.matchAll(/\b(?:margin|padding|gap|row-gap|column-gap)[a-z-]*:\s*([^;]+)/g)
      : line.matchAll(
          /\b(?:margin[A-Z]?[a-z]*|padding[A-Z]?[a-z]*|gap|rowGap|columnGap|[mp][xytrbl]|(?<=sx.*)[mp]|(?:column|row)?[sS]pacing)(?::\s*|=\{)(["'`][^"'`]*["'`]|-?[\d.]+)/g,
        );
    for (const [name, value] of gaps) {
      const units = !sheet && /^-?[\d.]+$/.test(value);
      const steps = units ? [value] : [...value.matchAll(/(-?[\d.]+)px/g)].map((match) => match[1]);
      const allowed = (step) =>
        (units && !/^(?:margin|padding)/.test(name) && unitSteps.has(step)) ||
        ((!units || /^(?:margin|padding|gap|rowGap|columnGap)/.test(name)) && pixelSteps.has(step));
      if (steps.some((step) => !allowed(Math.abs(Number(step))))) at("Take gaps from the spacing scale.");
    }
  }
  return failures;
}

export function styleViolations(path, source) {
  const failures = [];
  if (source.includes("\u00b7")) failures.push("Separate facts with commas through joinFacts, not with a middle dot.");
  if (path.endsWith(".po")) return failures;
  if (path !== "theme.ts" && !/\.(?:test|bench)\.tsx?$/.test(path) && !path.startsWith("test/")) failures.push(...scaleViolations(path, source));
  if (path !== "mui-classnames.test.tsx" && /app-Mui[A-Za-z]/.test(source)) {
    failures.push("Use exported MUI utility classes or component slots, not generated app-Mui class names.");
  }
  if (/\.(?:css|less)$/.test(path) && /\.chonky-[A-Za-z]/.test(source)) {
    failures.push("Use the application FileBrowser and Chonky theme props, not stylesheet selectors into Chonky's DOM.");
  }
  return failures;
}

export function checkStyles(root) {
  const errors = [];
  for (const entry of readdirSync(root, { withFileTypes: true, recursive: true })) {
    if (!entry.isFile() || !/\.(?:css|less|tsx?|po)$/.test(entry.name)) continue;
    const path = join(entry.parentPath, entry.name);
    const name = relative(root, path).replaceAll("\\", "/");
    if (name.startsWith("entity/") || name.startsWith("api/")) continue;
    for (const message of styleViolations(name, readFileSync(path, "utf8"))) errors.push(`${name}: ${message}`);
  }
  return errors;
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const errors = checkStyles(resolve(dirname(fileURLToPath(import.meta.url)), "../src"));
  if (errors.length) {
    console.error(errors.join("\n"));
    process.exitCode = 1;
  } else console.log("Shared style boundaries passed.");
}
