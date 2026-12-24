import { act, screen, waitFor } from "@testing-library/react";
import { renderPage, routed } from "@/state/test-render";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { RpcError } from "@protobuf-ts/runtime-rpc";
import { JobExecutionSettings, JobSettings, SettingsValue } from "@/entity";

const { get, update } = vi.hoisted(() => ({ get: vi.fn(), update: vi.fn() }));
vi.mock("@/api", () => ({ settingsCli: { get, update } }));
import { JobSettingsBrowser } from "./settings-jobs";

const execution = (readBatch: number) =>
  JobExecutionSettings.create({
    readBatch,
    readBufferMax: 4096,
    writeBufferMax: 4096,
    writeBatchSize: 256,
    flushIntervalMs: 1000,
    diskTurnMib: 64,
    bufferMemoryMib: 512,
  });
const value = (readBatch = 256) => SettingsValue.create({ value: { oneofKind: "job", job: JobSettings.create({ execution: execution(readBatch) }) } });

beforeEach(() => {
  get.mockReset().mockReturnValue({ response: Promise.resolve({ value: value() }) });
  update
    .mockReset()
    .mockImplementation(({ value: settings }: { value: SettingsValue }) => ({ response: Promise.resolve({ value: SettingsValue.clone(settings) }) }));
});

describe("Job Settings", () => {
  it("uses shared loading feedback only until settings arrive and keeps saved values on revisit", async () => {
    let finish!: (reply: { value: SettingsValue }) => void;
    get.mockReturnValueOnce({ response: new Promise((resolve) => (finish = resolve)) });
    const page = renderPage(<JobSettingsBrowser />);
    expect(screen.getByRole("progressbar", { name: "Loading settings" })).toBeVisible();
    expect(screen.queryByRole("spinbutton")).not.toBeInTheDocument();
    // Every editor keeps the same page action row while its values load.
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
    await act(async () => finish({ value: value() }));
    const batch = screen.getByRole("spinbutton", { name: "Manifest batch (items)" });
    await userEvent.clear(batch);
    await userEvent.type(batch, "128");
    await userEvent.click(screen.getByRole("button", { name: "Save" }));
    await screen.findByText("Settings saved.");
    page.rerender(<></>);
    page.rerender(routed(<JobSettingsBrowser />));
    expect(screen.getByRole("spinbutton", { name: "Manifest batch (items)" })).toHaveValue(128);
    expect(screen.queryByRole("progressbar")).not.toBeInTheDocument();
    await act(async () => {});
    // The initial load and Save's re-read of the latest group; revisiting adds none.
    expect(get).toHaveBeenCalledTimes(2);
  });

  it("saves pipeline limits through the shared typed Settings API and keeps the rest of the group", async () => {
    const stored = SettingsValue.create({ value: { oneofKind: "job", job: JobSettings.create({ execution: execution(256) }) } });
    get.mockReturnValue({ response: Promise.resolve({ value: stored }) });
    renderPage(<JobSettingsBrowser />);
    const batch = await screen.findByRole("spinbutton", { name: "Manifest batch (items)" });
    await waitFor(() => expect(batch).toHaveValue(256));
    await userEvent.clear(batch);
    await userEvent.type(batch, "128");
    await userEvent.click(screen.getByRole("button", { name: "Save" }));
    expect(update).toHaveBeenCalledExactlyOnceWith({
      value: { value: { oneofKind: "job", job: { execution: execution(128) } } },
    });
    await waitFor(() => expect(batch).toHaveValue(128));
    expect(screen.getByText("Settings saved.")).toBeInTheDocument();
  });

  it("keeps a draft the service rejects for correction in place", async () => {
    update.mockImplementationOnce(() => ({
      response: Promise.reject(new RpcError("flush interval must be at least 100 milliseconds", "INVALID_ARGUMENT")),
    }));
    renderPage(<JobSettingsBrowser />);
    const interval = await screen.findByRole("spinbutton", { name: "Result flush interval (ms)" });
    await waitFor(() => expect(interval).toHaveValue(1000));
    await userEvent.clear(interval);
    await userEvent.type(interval, "50");
    await userEvent.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByText("flush interval must be at least 100 milliseconds")).toBeInTheDocument();
    // A rejected draft is corrected in place; reloading would discard it.
    expect(screen.queryByRole("button", { name: /Reload saved settings|Retry/ })).not.toBeInTheDocument();
    expect(screen.getByRole("spinbutton", { name: "Result flush interval (ms)" })).toHaveValue(50);
  });

  it("flags a result batch larger than the result queue before saving", async () => {
    renderPage(<JobSettingsBrowser />);
    const batch = await screen.findByRole("spinbutton", { name: "Results per update" });
    await waitFor(() => expect(batch).toHaveValue(256));
    await userEvent.clear(batch);
    await userEvent.type(batch, "8192");
    expect(batch).toBeInvalid();
    expect(screen.getByText("Results per update must not exceed queued results.")).toBeVisible();
    await userEvent.click(screen.getByRole("button", { name: "Save" }));
    expect(update).not.toHaveBeenCalled();
    await userEvent.clear(batch);
    await userEvent.type(batch, "128");
    expect(batch).toBeValid();
    await userEvent.click(screen.getByRole("button", { name: "Save" }));
    expect(update).toHaveBeenCalledOnce();
  });

  it("flags buffer memory below four disk turns before saving", async () => {
    renderPage(<JobSettingsBrowser />);
    const memory = await screen.findByRole("spinbutton", { name: /^Buffer memory/ });
    await waitFor(() => expect(memory).toHaveValue(512));
    await userEvent.clear(memory);
    await userEvent.type(memory, "255");
    expect(memory).toBeInvalid();
    expect(screen.getByText("Buffer memory must hold at least four disk turns.")).toBeVisible();
    await userEvent.click(screen.getByRole("button", { name: "Save" }));
    expect(update).not.toHaveBeenCalled();
    await userEvent.clear(memory);
    await userEvent.type(memory, "256");
    expect(memory).toBeValid();
    await userEvent.click(screen.getByRole("button", { name: "Save" }));
    expect(update).toHaveBeenCalledOnce();
  });

  it("cancels unsaved changes", async () => {
    renderPage(<JobSettingsBrowser />);
    const batch = await screen.findByRole("spinbutton", { name: "Manifest batch (items)" });
    await userEvent.clear(batch);
    await userEvent.type(batch, "128");
    await userEvent.click(screen.getByRole("button", { name: "Cancel" }));
    expect(batch).toHaveValue(256);
    expect(update).not.toHaveBeenCalled();
  });

  it("disables every input until the authoritative Save response returns", async () => {
    let finish!: (reply: { value: SettingsValue }) => void;
    update.mockReturnValueOnce({ response: new Promise((resolve) => (finish = resolve)) });
    renderPage(<JobSettingsBrowser />);
    const batch = await screen.findByRole("spinbutton", { name: "Manifest batch (items)" });
    await userEvent.clear(batch);
    await userEvent.type(batch, "128");
    await userEvent.click(screen.getByRole("button", { name: "Save" }));
    for (const input of screen.getAllByRole("spinbutton")) expect(input).toBeDisabled();
    expect(screen.getByRole("button", { name: "Cancel" })).toBeDisabled();
    finish({ value: value(128) });
    await waitFor(() => expect(batch).toBeEnabled());
    expect(batch).toHaveValue(128);
  });

  it("keeps a failed Save draft editable and its error visible while retrying", async () => {
    let reject!: (error: Error) => void;
    update.mockImplementation(() => ({ response: new Promise((_, fail) => (reject = fail)) }));
    renderPage(<JobSettingsBrowser />);
    const batch = await screen.findByRole("spinbutton", { name: "Manifest batch (items)" });
    await userEvent.clear(batch);
    await userEvent.type(batch, "128");
    await userEvent.click(screen.getByRole("button", { name: "Save" }));
    reject(new Error("Job Settings unavailable"));
    expect(await screen.findByText("Job Settings unavailable")).toBeVisible();
    expect(batch).toHaveValue(128);
    expect(batch).toBeEnabled();
    await userEvent.click(screen.getByRole("button", { name: "Save" }));
    expect(screen.getByText("Job Settings unavailable")).toBeVisible();
    expect(batch).toBeDisabled();
    expect(screen.getByRole("button", { name: "Reload saved settings" })).toBeDisabled();
    reject(new Error("Still unavailable"));
    expect(await screen.findByText("Still unavailable")).toBeVisible();
    expect(batch).toHaveValue(128);
    expect(screen.getByRole("button", { name: "Save" })).toBeEnabled();
  });
});

it("retries a failed initial read without defaults and keeps its form while explicitly reloading", async () => {
  get.mockReturnValueOnce({ response: Promise.reject(new Error("Read unavailable")) });
  renderPage(<JobSettingsBrowser />);
  expect(await screen.findByText("Read unavailable")).toBeVisible();
  expect(screen.queryByRole("spinbutton")).not.toBeInTheDocument();
  expect(screen.queryByRole("progressbar")).not.toBeInTheDocument();
  let finish!: (reply: { value: SettingsValue }) => void;
  get.mockReturnValueOnce({ response: new Promise((resolve) => (finish = resolve)) });
  await userEvent.click(screen.getByRole("button", { name: "Retry" }));
  expect(screen.getAllByRole("progressbar")).toHaveLength(1);
  expect(screen.getByRole("button", { name: "Retry" })).toBeDisabled();
  expect(screen.queryByRole("spinbutton")).not.toBeInTheDocument();
  await act(async () => finish({ value: value() }));
  const batch = screen.getByRole("spinbutton", { name: "Manifest batch (items)" });
  await userEvent.clear(batch);
  await userEvent.type(batch, "128");
  update.mockImplementationOnce(() => ({ response: Promise.reject(new Error("Save unavailable")) }));
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  await screen.findByText("Save unavailable");
  get.mockReturnValueOnce({ response: new Promise((resolve) => (finish = resolve)) });
  await userEvent.click(screen.getByRole("button", { name: "Reload saved settings" }));
  expect(batch).toHaveValue(128);
  expect(batch).toBeDisabled();
  expect(screen.getAllByRole("progressbar")).toHaveLength(1);
  await act(async () => finish({ value: value(512) }));
  expect(batch).toHaveValue(512);
  expect(batch).toBeEnabled();
  expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  expect(screen.queryByRole("progressbar")).not.toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
  expect(get).toHaveBeenCalledTimes(4);
});
