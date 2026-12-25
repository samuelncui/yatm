// @vitest-environment node
import { describe, expect, it } from "vitest";
import design from "../../docs/architecture/visual-design.md?raw";
import { theme } from "./theme";

describe("The visual design document and the theme", () => {
  it("give every text role the same size, line height and weight", () => {
    const roles = [...design.matchAll(/^\| [^|]+ \| (\d+)\/(\d+) +\| (\d+) +\| ([^|]+) \|/gm)];
    const variants = roles.flatMap(([, size, line, weight, names]) => [...names.matchAll(/`(\w+)`/g)].map(([, name]) => ({ name, size, line, weight })));
    expect(variants.map(({ name }) => name).sort()).toEqual(["body1", "body2", "button", "caption", "h5", "h6", "overline", "subtitle1", "subtitle2"]);
    for (const { name, size, line, weight } of variants)
      expect(theme.typography[name as "body1"], name).toMatchObject({ fontSize: `${size}px`, lineHeight: `${line}px`, fontWeight: Number(weight) });
  });
});
