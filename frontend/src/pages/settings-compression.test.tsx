import { screen, waitFor } from "@testing-library/react";
import { renderPage } from "@/state/test-render";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { CompressionSettings, SettingsValue } from "@/entity";
import { activateLocale } from "@/i18n";

const { get, update } = vi.hoisted(() => ({ get: vi.fn(), update: vi.fn() }));
vi.mock("@/api", () => ({ fileBase: "/files", settingsCli: { get, update } }));
import { CompressionSettingsBrowser, extensionsError, parseExtensions } from "./settings-compression";

const builtin = ["zip", "jpg"];
const value = (settings: Partial<CompressionSettings> = {}) =>
  SettingsValue.create({ value: { oneofKind: "compression", compression: CompressionSettings.create({ builtinExcludedExtensions: builtin, ...settings }) } });
const open = () => renderPage(<CompressionSettingsBrowser />);

beforeEach(async () => {
  window.localStorage.clear();
  await activateLocale("en");
  get.mockReset().mockReturnValue({ response: Promise.resolve({ value: value() }) });
  update.mockReset().mockImplementation(({ value: settings }: { value: SettingsValue }) => {
    // The server returns what it saved on the next read.
    get.mockReturnValue({ response: Promise.resolve({ value: SettingsValue.clone(settings) }) });
    return { response: Promise.resolve({ value: SettingsValue.clone(settings) }) };
  });
});

describe("extension text", () => {
  it("splits on commas and whitespace and checks what the service rejects", () => {
    expect(parseExtensions(" jpg,PNG\n gif ,, ")).toEqual(["jpg", "PNG", "gif"]);
    expect(extensionsError(["jpg", "png"])).toBe("");
    expect(extensionsError(["tar.gz"])).not.toBe("");
    expect(extensionsError(["a/b"])).not.toBe("");
    expect(extensionsError(["a".repeat(256)])).not.toBe("");
    expect(extensionsError(["jpg", "JPG"])).not.toBe("");
  });
});

describe("Compression Settings", () => {
  it("shows the built-in excluded list and an empty only list until a list is set", async () => {
    open();
    const excluded = await screen.findByRole("textbox", { name: "Excluded extensions" });
    await waitFor(() => expect(excluded).toBeEnabled());
    expect(excluded).toHaveValue("zip, jpg");
    expect(screen.getByRole("textbox", { name: "Only-compress extensions" })).toHaveValue("");
    expect(screen.getByRole("button", { name: "Reset Excluded extensions to built-in" })).toBeDisabled();
    expect(screen.getByText("Built-in list.")).toBeVisible();
    expect(screen.getByText(/Files below 4 KiB are written as is/)).toBeVisible();
  });

  it("saves a typed list, keeps an emptied list explicit and resets a list to absent", async () => {
    get.mockReturnValue({ response: Promise.resolve({ value: value({ onlyExtensions: { extensions: ["txt"] } }) }) });
    open();
    const excluded = await screen.findByRole("textbox", { name: "Excluded extensions" });
    await waitFor(() => expect(excluded).toBeEnabled());
    await userEvent.clear(excluded);
    await userEvent.type(excluded, "log, PNG");
    await userEvent.clear(screen.getByRole("textbox", { name: "Only-compress extensions" }));
    await userEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(update).toHaveBeenCalledOnce());
    const saved = update.mock.calls[0][0].value.value.compression;
    expect(saved.excludedExtensions.extensions).toEqual(["log", "PNG"]);
    expect(saved.onlyExtensions.extensions).toEqual([]);

    await userEvent.click(await screen.findByRole("button", { name: "Reset Excluded extensions to built-in" }));
    expect(excluded).toHaveValue("zip, jpg");
    await userEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(update).toHaveBeenCalledTimes(2));
    const reset = update.mock.calls[1][0].value.value.compression;
    expect(reset.excludedExtensions).toBeUndefined();
    expect(reset.onlyExtensions.extensions).toEqual([]);
  });

  it("does not save an invalid list", async () => {
    open();
    const only = await screen.findByRole("textbox", { name: "Only-compress extensions" });
    await waitFor(() => expect(only).toBeEnabled());
    await userEvent.type(only, "tar.gz");
    expect(screen.getByText("An extension is written without a dot or slash and is at most 255 bytes.")).toBeVisible();
    await userEvent.click(screen.getByRole("button", { name: "Save" }));
    expect(update).not.toHaveBeenCalled();
  });
});
