import assert from "node:assert/strict";
import test from "node:test";
import { styleViolations } from "./check-styles.mjs";

test("catches the historical overrides without rejecting layout or supported slots", () => {
  assert.equal(styleViolations("page.less", ".app-MuiButton-root { padding: 8px }").length, 1);
  assert.equal(styleViolations("page.tsx", 'sx={{ "& .app-MuiDialog-paper": {} }}').length, 1);
  assert.equal(styleViolations("page.less", ".chonky-baseButton { &:hover { color: blue !important; } }").length, 1);
  assert.equal(styleViolations("page.less", ".chonky-baseButton { margin: 4px; }").length, 1);
  assert.equal(styleViolations("page.less", ".chonky-chonkyRoot { border-radius: 12px !important; }").length, 1);
  assert.equal(styleViolations("page.less", ".selection-browser > .file-browser { flex: 1; }").length, 0);
  assert.equal(styleViolations("page.tsx", "sx={{ [`& .${dialogClasses.paper}`]: { margin: 1 } }}").length, 0);
  assert.equal(styleViolations("mui-classnames.test.tsx", 'expect(buttonClasses.root).toBe("app-MuiButton-root")').length, 0);
});

test("rejects sizes, colours and gaps outside the scales", () => {
  for (const [path, source] of [
    ["page.less", ".title { font-size: 13px; }"],
    ["page.less", ".title { font-weight: 700; }"],
    ["page.less", ".title { color: #667085; }"],
    ["page.less", ".title { background: rgba(15, 23, 42, 0.08); }"],
    ["page.less", ".title { padding: 10px 16px; }"],
    ["page.less", ".title { gap: 6px; }"],
    ["page.tsx", "sx={{ fontSize: 13 }}"],
    ["page.tsx", 'sx={{ color: "#344054" }}'],
    ["page.tsx", 'sx={{ padding: "7px 9px" }}'],
    ["page.tsx", "sx={{ px: 2.5 }}"],
    ["page.tsx", "<Stack spacing={1.25}>"],
    ["page.tsx", "<Typography fontSize={13}>"],
    ["page.tsx", 'sx={{ p: "18px 20px" }}'],
    ["page.tsx", "sx={{ columnGap: 5 }}"],
    ["page.less", ".title { font: 13px/1 serif; }"],
    ["page.tsx", "{kind} \u00b7 {size}"],
    ["locales/zh-CN/messages.po", 'msgstr "{kind} \u00b7 {size}"'],
  ])
    assert.equal(styleViolations(path, source).length, 1, source);
});

test("accepts the scales, the theme itself, the sidebar's colours and icon sizes", () => {
  for (const [path, source] of [
    ["page.less", ".title { font: var(--yatm-font-caption); padding: 8px 16px; margin: 0 auto; color: var(--yatm-palette-text-secondary); }"],
    ["page.less", ".pane { outline: 2px solid rgba(var(--yatm-palette-primary-mainChannel) / 0.4); }"],
    ["app.less", "--sidebar-text: #aebdd0;"],
    ["theme.ts", 'primary: { main: "#2563eb" }, padding: 7'],
    ["page.tsx", "sx={{ px: { xs: 1.5, md: 3 }, mt: -1.5, gap: 1 }}"],
    ["page.tsx", '"& svg": { fontSize: 20 },'],
    ["page.tsx", "// See issue #123 and #abcdef."],
    ["page.tsx", '<a href="#add">'],
    ["page.tsx", "createSeries({ k: 10, m: 6 })"],
    ["page.test.tsx", 'expect(dot).toHaveStyle({ color: "#15803d" })'],
  ])
    assert.deepEqual(styleViolations(path, source), [], source);
});
