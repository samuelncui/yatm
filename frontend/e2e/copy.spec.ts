import { expect, test, type Locator } from "@playwright/test";

const row = (pane: Locator, name: string) => pane.locator("[data-chonky-file-id]", { has: pane.page().getByTitle(name, { exact: true }) });

// Runs against the Demo, whose Documents folder holds archived Files.
test("a copied folder shows its Files as archived and a Restore starts from the copy", async ({ page }) => {
  await page.goto("/file");
  await expect(page.locator('meta[name="yatm-commit"]')).toHaveAttribute("content", process.env.YATM_BROWSER_COMMIT!);
  const pane = page.getByRole("region", { name: "Left file pane" });
  const folder = `Copy check ${Date.now()}`;
  const other = `Drag check ${Date.now()}`;
  for (const name of [folder, other]) {
    await pane.getByRole("button", { name: "Create a folder", exact: true }).click();
    const prompt = page.getByRole("dialog", { name: "New folder" });
    await prompt.getByRole("textbox", { name: "Name" }).fill(name);
    await prompt.getByRole("button", { name: "Create", exact: true }).click();
    await expect(row(pane, name)).toBeVisible();
  }

  // Copy to… uses the folder chooser.
  await row(pane, "Documents").click({ button: "right" });
  await page.getByRole("menuitem", { name: "Copy to…", exact: true }).click();
  const chooser = page.getByRole("dialog", { name: "Copy to…" });
  await chooser.getByRole("button", { name: folder, exact: true }).dblclick();
  await chooser.getByRole("button", { name: "Choose", exact: true }).click();
  await expect(page.getByText("Copy finished. Left out without a saved version: 0. Already there: 0.")).toBeVisible();

  // Dragging with a copy modifier leaves the source. Alt adds a copy elsewhere; Ctrl onto the first
  // folder, which holds one already, finds every File there.
  for (const [key, target, existing] of [
    ["Alt", other, "0"],
    ["Control", folder, "[1-9]\\d*"],
  ] as const) {
    await page.keyboard.down(key);
    await row(pane, "Documents").dragTo(row(pane, target));
    await page.keyboard.up(key);
    await expect(page.getByText(new RegExp(`Already there: ${existing}\\.$`)).last()).toBeVisible();
    await expect(row(pane, "Documents")).toBeVisible();
  }

  // The copy has no local file and is archived.
  await row(pane, folder).dblclick();
  await row(pane, "Documents").dblclick();
  const copied = row(pane, "vendor-contract.txt");
  await expect(copied).toBeVisible();
  await expect(copied.locator('[title*="Archive available"], [aria-label*="Archive available"]').first()).toBeAttached();

  // A Restore of the copy is created from it.
  await copied.click({ button: "right" });
  await page.getByRole("menuitem", { name: "Add to Restore list", exact: true }).click();
  await page.goto("/restore");
  await page.getByRole("button", { name: "Restore…", exact: true }).click();
  const dialog = page.getByRole("dialog", { name: "Restore", exact: true });
  await dialog.getByRole("button", { name: "Choose restore target" }).click();
  const target = page.getByRole("dialog", { name: "Choose restore target" });
  await target.getByRole("combobox", { name: "Location" }).click();
  await page.getByRole("option", { name: /Restored files/ }).click();
  await target.getByRole("button", { name: "Choose", exact: true }).click();
  await dialog.getByRole("button", { name: "Prepare restore", exact: true }).click();
  await expect(page).toHaveURL(/\/jobs/);
});
