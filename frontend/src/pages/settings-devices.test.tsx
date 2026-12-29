import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createMemoryRouter, RouterProvider } from "react-router";
import { beforeEach, expect, it, vi } from "vitest";
import { render, renderPage } from "@/state/test-render";
import { createAppStore, type AppStore } from "@/state/store";
import {
  CompressionLevel,
  DeviceSettings,
  InspectDeviceResponse,
  SettingsValue,
  TapeDeviceReport,
  TapeReadOrder,
  TapeReadParameters,
  TapeRecordMode,
} from "@/entity";
const { get, update, listDevices, inspectDevice } = vi.hoisted(() => ({ get: vi.fn(), update: vi.fn(), listDevices: vi.fn(), inspectDevice: vi.fn() }));
vi.mock("@/api", () => ({ settingsCli: { get, update }, mediaCli: { listDevices, inspectDevice } }));
import { DeviceSettingsBrowser } from "./settings-devices";
const value = () =>
  SettingsValue.create({
    value: {
      oneofKind: "device",
      device: DeviceSettings.create({
        devices: [
          {
            device: "drive",
            options: {
              oneofKind: "tape",
              tape: {
                readOrder: TapeReadOrder.UNSPECIFIED,
                defaultFormat: "ltfs_v1",
                tarFormat: { recordBytes: 262144 },
                readParameters: [],
              },
            },
          },
          {
            device: "removed",
            options: { oneofKind: "tape", tape: { readOrder: TapeReadOrder.UNSPECIFIED, defaultFormat: "tar_pax_v1", readParameters: [] } },
          },
        ],
      }),
    },
  });
beforeEach(() => {
  vi.resetAllMocks();
  get.mockReturnValue({ response: Promise.resolve({ value: value() }) });
  update.mockImplementation(({ value }: { value: SettingsValue }) => ({ response: Promise.resolve({ value }) }));
  listDevices.mockReturnValue({ response: Promise.resolve({ devices: [{ device: "drive", kind: 1, busy: false, detail: "" }] }) });
  inspectDevice.mockReturnValue({ response: Promise.resolve(InspectDeviceResponse.create()) });
});
it("saves a planning budget above 600 seconds without hardware access", async () => {
  renderPage(<DeviceSettingsBrowser />);
  await screen.findByText(/Tar settings are inactive for LTFS/);
  await userEvent.click(screen.getByRole("button", { name: /Advanced/ }));
  fireEvent.change(screen.getByRole("spinbutton", { name: "Read planning budget (seconds)" }), { target: { value: "1800" } });
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  await screen.findByText("Settings saved.");
  const tape = update.mock.calls[0][0].value.value.device.devices[0].options.tape;
  expect(tape.readPlanningSeconds).toBe(1800);
  expect(inspectDevice).toHaveBeenCalledOnce();
});
it("rejects a zero planning budget and preserves unspecified defaults when cleared", async () => {
  renderPage(<DeviceSettingsBrowser />);
  await screen.findByText(/Tar settings are inactive for LTFS/);
  const advanced = screen.getByRole("button", { name: /Advanced/ });
  await userEvent.click(advanced);
  const budget = screen.getByRole("spinbutton", { name: "Read planning budget (seconds)" });
  expect(budget).toHaveValue(null);
  fireEvent.change(screen.getByRole("spinbutton", { name: "Record size (bytes)" }), { target: { value: "524288" } });
  fireEvent.change(budget, { target: { value: "0" } });
  await userEvent.click(advanced);
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  expect(update).not.toHaveBeenCalled();
  expect(advanced).toHaveAttribute("aria-expanded", "true");
  expect(await screen.findByText(/Read planning budget must be a whole number/)).toBeVisible();
  fireEvent.change(budget, { target: { value: "" } });
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  await screen.findByText("Settings saved.");
  const tape = update.mock.calls[0][0].value.value.device.devices[0].options.tape;
  expect(tape.readPlanningSeconds).toBeUndefined();
});
it("retains inactive tar settings and explicit false without hardware access on Save", async () => {
  renderPage(<DeviceSettingsBrowser />);
  await screen.findByText(/Tar settings are inactive for LTFS/);
  const advanced = screen.getByRole("button", { name: /Advanced.*Tar records variable, .*; read planning/ });
  expect(advanced).toHaveAttribute("aria-expanded", "false");
  await userEvent.click(advanced);
  fireEvent.change(screen.getByRole("spinbutton", { name: "Record size (bytes)" }), { target: { value: "524288" } });
  await userEvent.click(advanced);
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  await screen.findByText("Settings saved.");
  const saved = update.mock.calls[0][0].value.value.device;
  expect(saved.devices[0].options.tape.tarFormat).toEqual({ recordBytes: 524288 });
  expect(saved.devices[1].device).toBe("removed");
  expect(inspectDevice).toHaveBeenCalledOnce();
});
it("expands Advanced for an invalid retained size and keeps the draft", async () => {
  renderPage(<DeviceSettingsBrowser />);
  await screen.findByText(/Tar settings are inactive for LTFS/);
  const advanced = screen.getByRole("button", { name: /Advanced/ });
  await userEvent.click(advanced);
  fireEvent.change(screen.getByRole("spinbutton", { name: "Record size (bytes)" }), { target: { value: "513" } });
  await userEvent.click(advanced);
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  expect(await screen.findByText(/Record size must be a multiple/)).toBeVisible();
  expect(advanced).toHaveAttribute("aria-expanded", "true");
  expect(screen.getByRole("spinbutton", { name: "Record size (bytes)" })).toHaveValue(513);
  expect(update).not.toHaveBeenCalled();
});

it("keeps read order visible and page actions together while encryption belongs to scripts", async () => {
  renderPage(<DeviceSettingsBrowser />);
  await screen.findByText(/Tar settings are inactive for LTFS/);
  expect(screen.getByRole("combobox", { name: "Read order" })).toBeVisible();
  expect(screen.getByRole("button", { name: /Advanced/ })).toHaveAttribute("aria-expanded", "false");
  expect(screen.getByRole("button", { name: /^Read parameters/ })).toHaveAttribute("aria-expanded", "false");
  expect(screen.getByRole("button", { name: /Device details/ })).toHaveAttribute("aria-expanded", "false");
  expect(screen.queryByRole("combobox", { name: "Tar hardware encryption" })).not.toBeInTheDocument();
  expect(screen.queryByText(/Encrypt script/)).not.toBeInTheDocument();
  // The Device chooser scopes every section, so it, its availability and the list refresh below it precede them, apart from Save and Cancel.
  const device = screen.getByRole("combobox", { name: "Device" });
  const refresh = screen.getByRole("button", { name: "Refresh devices" });
  expect(device).toHaveAccessibleDescription("Available");
  expect(device.compareDocumentPosition(refresh)).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
  expect(refresh.compareDocumentPosition(screen.getByText("Device defaults"))).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
  expect(
    within(screen.getByRole("button", { name: "Save" }).parentElement!)
      .getAllByRole("button")
      .map((button) => button.textContent),
  ).toEqual(["Save", "Cancel"]);
  // Refreshing the device list reports itself, not a reload of saved Device settings.
  let listed!: (value: unknown) => void;
  listDevices.mockReturnValueOnce({ response: new Promise((resolve) => (listed = resolve)) });
  await userEvent.click(refresh);
  expect(await screen.findByRole("progressbar", { name: "Loading devices" })).toBeInTheDocument();
  expect(screen.queryByRole("progressbar", { name: "Loading settings" })).not.toBeInTheDocument();
  await act(async () => listed({ devices: [{ device: "drive", kind: 1, busy: false, detail: "" }] }));
  expect(screen.queryByRole("progressbar", { name: "Loading devices" })).not.toBeInTheDocument();
  expect(listDevices).toHaveBeenCalledTimes(2);
  // A refreshed list may have freed the drive, so the drive is asked again.
  expect(inspectDevice).toHaveBeenCalledTimes(2);
});

it("edits Auto offline, preserves unspecified and inactive read-order settings", async () => {
  renderPage(<DeviceSettingsBrowser />);
  await screen.findByText(/Tar settings are inactive for LTFS/);
  const advanced = screen.getByRole("button", { name: /Advanced/ });
  await userEvent.click(advanced);
  expect(screen.getByRole("combobox", { name: "Read order" })).toHaveTextContent("Logical");
  fireEvent.change(screen.getByRole("spinbutton", { name: "Record size (bytes)" }), { target: { value: "524288" } });
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  await screen.findByText("Settings saved.");
  expect(update.mock.calls[0][0].value.value.device.devices[0].options.tape.readOrder).toBe(TapeReadOrder.UNSPECIFIED);
  await userEvent.click(screen.getByRole("combobox", { name: "Read order" }));
  await userEvent.click(screen.getByRole("option", { name: "Auto" }));
  await userEvent.click(advanced);
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  await screen.findByText("Settings saved.");
  const settings = update.mock.calls[1][0].value.value.device;
  expect(settings.devices[0].options.tape.readOrder).toBe(TapeReadOrder.AUTO);
  expect(settings.devices[1].options.tape.readOrder).toBe(TapeReadOrder.UNSPECIFIED);
  expect(inspectDevice).toHaveBeenCalledOnce();
});

it("keeps unsupported read order visible outside Advanced", async () => {
  const saved = value();
  if (saved.value.oneofKind !== "device" || saved.value.device.devices[0].options.oneofKind !== "tape") throw new Error("Tape settings required");
  saved.value.device.devices[0].options.tape.readOrder = 99 as TapeReadOrder;
  get.mockReturnValue({ response: Promise.resolve({ value: saved }) });
  renderPage(<DeviceSettingsBrowser />);
  await screen.findByText(/Tar settings are inactive for LTFS/);
  const advanced = screen.getByRole("button", { name: /Advanced/ });
  expect(advanced).toHaveAttribute("aria-expanded", "false");
  await userEvent.click(screen.getByRole("combobox", { name: "Default Tape format" }));
  await userEvent.click(screen.getByRole("option", { name: "Tar" }));
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  expect(await screen.findByText("Choose Logical or Auto read order.")).toBeVisible();
  expect(advanced).toHaveAttribute("aria-expanded", "false");
  expect(screen.getByRole("combobox", { name: "Read order" })).toHaveTextContent("99 (unsupported)");
  expect(update).not.toHaveBeenCalled();
  await userEvent.click(screen.getByRole("combobox", { name: "Read order" }));
  await userEvent.click(screen.getByRole("option", { name: "Logical" }));
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  await screen.findByText("Settings saved.");
  expect(update.mock.calls[0][0].value.value.device.devices[0].options.tape.readOrder).toBe(TapeReadOrder.LOGICAL);
  expect(inspectDevice).toHaveBeenCalledOnce();
});

it.each([undefined, 0, 5, 30, 4294967295])("saves capacity polling %s with optional presence and other defaults intact", async (seconds) => {
  renderPage(<DeviceSettingsBrowser />);
  await screen.findByText(/Tar settings are inactive for LTFS/);
  const advanced = screen.getByRole("button", { name: /Advanced/ });
  expect(advanced).toHaveAttribute("aria-expanded", "false");
  expect(advanced).toHaveTextContent("capacity polling Auto (5 seconds)");
  await userEvent.click(advanced);
  const interval = screen.getByRole("spinbutton", { name: "Tar capacity polling interval (seconds)" });
  expect(interval).toHaveValue(null);
  expect(interval).toHaveAttribute("placeholder", "Auto (5 seconds)");
  expect(screen.getByText(/Empty for Auto, 0 for Off/)).toBeVisible();
  fireEvent.change(interval, { target: { value: seconds === undefined ? "" : String(seconds) } });
  fireEvent.change(screen.getByRole("spinbutton", { name: "Record size (bytes)" }), { target: { value: "524288" } });
  await userEvent.click(advanced);
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  await screen.findByText("Settings saved.");
  const settings = update.mock.calls[0][0].value.value.device;
  expect(settings.devices[0].options.tape.capacityPollIntervalSeconds).toBe(seconds);
  expect(settings.devices[0].options.tape).toMatchObject({
    readOrder: TapeReadOrder.UNSPECIFIED,
    defaultFormat: "ltfs_v1",
    tarFormat: { recordBytes: 524288 },
  });
  expect(settings.devices[1].options.tape.capacityPollIntervalSeconds).toBeUndefined();
  expect(settings.devices[1].options.tape.defaultFormat).toBe("tar_pax_v1");
  expect(advanced).toHaveTextContent(`capacity polling ${seconds === undefined ? "Auto (5 seconds)" : seconds === 0 ? "Off" : `${seconds} seconds`}`);
  expect(inspectDevice).toHaveBeenCalledOnce();
});

it("loads an explicit Off setting, restores it on Cancel and clears it back to Auto", async () => {
  const saved = value();
  if (saved.value.oneofKind !== "device" || saved.value.device.devices[0].options.oneofKind !== "tape") throw new Error("Tape settings required");
  saved.value.device.devices[0].options.tape.capacityPollIntervalSeconds = 0;
  get.mockReturnValue({ response: Promise.resolve({ value: saved }) });
  renderPage(<DeviceSettingsBrowser />);
  await screen.findByText(/Tar settings are inactive for LTFS/);
  const advanced = screen.getByRole("button", { name: /Advanced/ });
  expect(advanced).toHaveTextContent("capacity polling Off");
  await userEvent.click(advanced);
  const interval = screen.getByRole("spinbutton", { name: "Tar capacity polling interval (seconds)" });
  expect(interval).toHaveValue(0);
  fireEvent.change(interval, { target: { value: "15" } });
  await userEvent.click(screen.getByRole("button", { name: "Cancel" }));
  expect(interval).toHaveValue(0);
  fireEvent.change(interval, { target: { value: "" } });
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  await screen.findByText("Settings saved.");
  expect(update.mock.calls[0][0].value.value.device.devices[0].options.tape.capacityPollIntervalSeconds).toBeUndefined();
  expect(advanced).toHaveTextContent("capacity polling Auto (5 seconds)");
  expect(inspectDevice).toHaveBeenCalledOnce();
});

it.each(["-1", "1", "4", "5.5", "4294967296"])("rejects capacity polling interval %s before Save and expands Advanced", async (seconds) => {
  renderPage(<DeviceSettingsBrowser />);
  await screen.findByText(/Tar settings are inactive for LTFS/);
  const advanced = screen.getByRole("button", { name: /Advanced/ });
  await userEvent.click(advanced);
  const interval = screen.getByRole("spinbutton", { name: "Tar capacity polling interval (seconds)" });
  fireEvent.change(interval, { target: { value: seconds } });
  await userEvent.click(advanced);
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  expect(await screen.findByText("Capacity polling interval must be 0 (Off) or a whole number between 5 and 4294967295 seconds.")).toBeVisible();
  expect(advanced).toHaveAttribute("aria-expanded", "true");
  expect(interval).toHaveValue(Number(seconds));
  expect(update).not.toHaveBeenCalled();
  expect(inspectDevice).toHaveBeenCalledOnce();
});

it("keeps the custom polling interval and save error for a retry without hardware access", async () => {
  update.mockImplementationOnce(() => ({ response: Promise.reject(new Error("Device settings could not be saved")) }));
  renderPage(<DeviceSettingsBrowser />);
  await screen.findByText(/Tar settings are inactive for LTFS/);
  await userEvent.click(screen.getByRole("button", { name: /Advanced/ }));
  const interval = screen.getByRole("spinbutton", { name: "Tar capacity polling interval (seconds)" });
  fireEvent.change(interval, { target: { value: "30" } });
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  expect(await screen.findByText("Device settings could not be saved")).toBeVisible();
  expect(interval).toHaveValue(30);
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  await screen.findByText("Settings saved.");
  expect(update).toHaveBeenCalledTimes(2);
  expect(update.mock.calls[1][0].value.value.device.devices[0].options.tape.capacityPollIntervalSeconds).toBe(30);
  expect(inspectDevice).toHaveBeenCalledOnce();
});

const builtinLTO4 = TapeReadParameters.create({
  appliesTo: { densityCode: 0x46 },
  geometry: { nominalWraps: 56 },
  positioning: { baseSeconds: 6.15, approachReversalSeconds: 4.78, seekSecondsPerWrap: 90.4, streamingBytes: 761800000n },
  reading: { bytesPerSecond: 120e6 },
  completion: { fullSpanSeconds: 93, fixedSeconds: 19, ltfsUnmountSeconds: 12.61 },
  sourceReference: "built-in (LTO-4 specifications and HP LTO-5 calibration sequence)",
});
const builtinLTO5 = TapeReadParameters.create({
  appliesTo: { densityCode: 0x58 },
  geometry: { nominalWraps: 80 },
  positioning: { baseSeconds: 6.15, approachReversalSeconds: 4.78, seekSecondsPerWrap: 93.3, streamingBytes: 888800000n },
  reading: { bytesPerSecond: 140e6 },
  completion: { fullSpanSeconds: 96, fixedSeconds: 19, ltfsUnmountSeconds: 12.61 },
  sourceReference: "built-in (HP LTO-5 calibration sequence)",
});
const calibratedLTO5 = TapeReadParameters.create({
  ...TapeReadParameters.clone(builtinLTO5),
  positioning: { baseSeconds: 6.09, approachReversalSeconds: 4.77, seekSecondsPerWrap: 93.52, streamingBytes: 799804688n },
  sourceReference: "Calibration Job 12",
});
const lto4Row = "LTO-4 | 6.15 s | 90.40 s | 4.78 s | 761.8 MB | 120.0 MB/s | Edit";
const lto5Row = "LTO-5 | 6.15 s | 93.30 s | 4.78 s | 888.8 MB | 140.0 MB/s | Edit";
const calibratedRow = "LTO-5 | 6.09 s | 93.52 s | 4.77 s | 799.8 MB | 140.0 MB/s | Edit";

// server holds what the settings service of openParameters has stored.
const server = { value: value() };
const storeParameters = (readParameters: TapeReadParameters[]) => {
  server.value = SettingsValue.clone(server.value);
  if (server.value.value.oneofKind !== "device" || server.value.value.device.devices[0].options.oneofKind !== "tape") throw new Error("Tape settings required");
  server.value.value.device.devices[0].options.tape.readParameters = readParameters;
};

// openParameters opens the page of a drive with the given values and expands its Read parameters.
const openParameters = async (readParameters: TapeReadParameters[] = [], supportedDensityCodes = [0x46, 0x58], store?: AppStore) => {
  const saved = value();
  if (saved.value.oneofKind !== "device" || saved.value.device.devices[0].options.oneofKind !== "tape") throw new Error("Tape settings required");
  saved.value.device.builtinReadParameters = [builtinLTO4, builtinLTO5];
  saved.value.device.devices[0].options.tape.readParameters = readParameters;
  server.value = saved;
  get.mockImplementation(() => ({ response: Promise.resolve({ value: server.value }) }));
  update.mockImplementation(({ value }: { value: SettingsValue }) => {
    server.value = value;
    return { response: Promise.resolve({ value }) };
  });
  inspectDevice.mockReturnValue({
    response: Promise.resolve(
      InspectDeviceResponse.create({ device: { device: "drive" }, report: { oneofKind: "tape", tape: TapeDeviceReport.create({ supportedDensityCodes }) } }),
    ),
  });
  renderPage(<DeviceSettingsBrowser />, { store });
  await screen.findByText(/Tar settings are inactive for LTFS/);
  await userEvent.click(screen.getByRole("button", { name: /^Read parameters/ }));
};

const rows = () =>
  within(screen.getByRole("table", { name: "Read parameters" }))
    .getAllByRole<HTMLTableRowElement>("row")
    .slice(1)
    .map((row) => [...row.cells].map((cell) => cell.textContent).join(" | "));

const editGeneration = async (generation: string) => {
  await userEvent.click(screen.getByRole("button", { name: `Edit read parameters for ${generation}` }));
  return within(await screen.findByRole("dialog", { name: `Read parameters for ${generation}` }));
};

const savedParameters = (call = 0) => update.mock.calls[call][0].value.value.device.devices[0].options.tape.readParameters;
const dialogClosed = () => waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());

it("lists every generation the drive reads in the same way, whatever its values come from", async () => {
  await openParameters([calibratedLTO5]);
  await waitFor(() => expect(rows()).toEqual([lto4Row, calibratedRow]));
  expect(within(screen.getByRole("table", { name: "Read parameters" })).queryByText(/Calibration|built-in/i)).not.toBeInTheDocument();
  expect(screen.queryByText(/has not reported which generations/)).not.toBeInTheDocument();
  for (const [generation, base] of [
    ["LTO-4", "6.15"],
    ["LTO-5", "6.09"],
  ]) {
    const dialog = await editGeneration(generation);
    expect(dialog.getAllByRole("textbox")).toHaveLength(10);
    expect(dialog.getByRole("textbox", { name: "Fixed positioning time (s)" })).toHaveValue(base);
    expect(dialog.getAllByRole("button", { name: /^(Save|Cancel|Reset to built-in)$/ })).toHaveLength(3);
    await userEvent.click(dialog.getByRole("button", { name: "Cancel" }));
    await dialogClosed();
  }
  expect(update).not.toHaveBeenCalled();
  expect(inspectDevice).toHaveBeenCalledOnce();
});

it("lists every known generation and says why while the drive has not reported its own", async () => {
  await openParameters([], []);
  expect(rows()).toEqual([lto4Row, lto5Row]);
  expect(screen.getByText(/The drive has not reported which generations it reads/)).toBeVisible();
});

it("saves the edited generation at once and keeps the unsaved edits of the page", async () => {
  await openParameters([calibratedLTO5]);
  await userEvent.click(screen.getByRole("combobox", { name: "Read order" }));
  await userEvent.click(screen.getByRole("option", { name: "Auto" }));

  const dialog = await editGeneration("LTO-4");
  fireEvent.change(dialog.getByRole("textbox", { name: "Fixed positioning time (s)" }), { target: { value: "5.2" } });
  await userEvent.click(dialog.getByRole("button", { name: "Save" }));
  await dialogClosed();
  const own = { ...builtinLTO4, positioning: { ...builtinLTO4.positioning, baseSeconds: 5.2 }, sourceReference: "" };
  expect(savedParameters()).toEqual([calibratedLTO5, own]);
  // Only this generation was stored; the read order still waits for the page.
  expect(update.mock.calls[0][0].value.value.device.devices[0].options.tape.readOrder).toBe(TapeReadOrder.UNSPECIFIED);
  expect(rows()).toEqual([lto4Row.replace("6.15", "5.20"), calibratedRow]);
  expect(screen.getByRole("combobox", { name: "Read order" })).toHaveTextContent("Auto");

  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  await screen.findByText("Settings saved.");
  expect(update.mock.calls[1][0].value.value.device.devices[0].options.tape.readOrder).toBe(TapeReadOrder.AUTO);
  expect(savedParameters(1)).toEqual([calibratedLTO5, own]);
  expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
});

it("returns a generation to its built-in values through the same dialog", async () => {
  await openParameters([calibratedLTO5]);
  const dialog = await editGeneration("LTO-5");
  await userEvent.click(dialog.getByRole("button", { name: "Reset to built-in" }));
  expect(dialog.getByRole("textbox", { name: "Fixed positioning time (s)" })).toHaveValue("6.15");
  expect(update).not.toHaveBeenCalled();
  await userEvent.click(dialog.getByRole("button", { name: "Save" }));
  await dialogClosed();
  expect(savedParameters()).toEqual([]);
  expect(rows()).toEqual([lto4Row, lto5Row]);
  // The page has no edit of its own left to save.
  expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
});

it("shows invalid text at its field and a refused save in the dialog, and keeps what was typed", async () => {
  await openParameters();
  const dialog = await editGeneration("LTO-5");
  const field = dialog.getByRole("textbox", { name: "Filemark overhead (s)" });
  fireEvent.change(field, { target: { value: "-1" } });
  expect(dialog.getByText("Must be nonnegative.")).toBeVisible();
  expect(field).toHaveAttribute("aria-invalid", "true");
  expect(dialog.getByRole("button", { name: "Save" })).toBeDisabled();
  fireEvent.change(field, { target: { value: "0.5" } });

  update.mockImplementationOnce(() => ({ response: Promise.reject(new Error("Device settings could not be saved")) }));
  await userEvent.click(dialog.getByRole("button", { name: "Save" }));
  expect(await dialog.findByText("Device settings could not be saved")).toBeVisible();
  expect(field).toHaveValue("0.5");
  await userEvent.click(dialog.getByRole("button", { name: "Save" }));
  await dialogClosed();
  expect(savedParameters(1)[0].reading).toEqual({ bytesPerSecond: 140e6, filemarkOverheadSeconds: 0.5 });
});

it("stores nothing for an unchanged generation", async () => {
  await openParameters();
  const dialog = await editGeneration("LTO-5");
  await userEvent.click(dialog.getByRole("button", { name: "Save" }));
  await dialogClosed();
  expect(update).not.toHaveBeenCalled();
});

it("keeps read parameters that a Calibration stored while the page was open", async () => {
  await openParameters();
  storeParameters([calibratedLTO5]);
  await userEvent.click(screen.getByRole("combobox", { name: "Read order" }));
  await userEvent.click(screen.getByRole("option", { name: "Auto" }));
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  await screen.findByText("Settings saved.");
  expect(savedParameters()).toEqual([calibratedLTO5]);
  expect(rows()).toEqual([lto4Row, calibratedRow]);
});

it("keeps the entry that a dialog added for a second drive while the first has unsaved edits", async () => {
  listDevices.mockReturnValue({
    response: Promise.resolve({
      devices: [
        { device: "drive", kind: 1, busy: false, detail: "" },
        { device: "drive-b", kind: 1, busy: false, detail: "" },
      ],
    }),
  });
  await openParameters();
  await userEvent.click(screen.getByRole("combobox", { name: "Read order" }));
  await userEvent.click(screen.getByRole("option", { name: "Auto" }));
  await userEvent.click(screen.getByRole("combobox", { name: "Device" }));
  await userEvent.click(screen.getByRole("option", { name: "drive-b" }));
  const dialog = await editGeneration("LTO-5");
  fireEvent.change(dialog.getByRole("textbox", { name: "Fixed positioning time (s)" }), { target: { value: "5.2" } });
  await userEvent.click(dialog.getByRole("button", { name: "Save" }));
  await dialogClosed();

  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  await screen.findByText("Settings saved.");
  const { devices } = update.mock.calls[1][0].value.value.device;
  expect(devices.map((entry: { device: string }) => entry.device)).toEqual(["drive", "removed", "drive-b"]);
  expect(devices[0].options.tape.readOrder).toBe(TapeReadOrder.AUTO);
  expect(devices[2].options.tape.readParameters[0].positioning.baseSeconds).toBe(5.2);
});

it("reads the settings again when it opens, for read parameters a Calibration stored since", async () => {
  const store = createAppStore();
  await openParameters([], undefined, store);
  cleanup();
  storeParameters([calibratedLTO5]);
  renderPage(<DeviceSettingsBrowser />, { store });
  await userEvent.click(screen.getByRole("button", { name: /^Read parameters/ }));
  await waitFor(() => expect(rows()).toEqual([lto4Row, calibratedRow]));
});

it("shows no report of the first drive under a linked device that the settings name later", async () => {
  let load!: (value: unknown) => void;
  get.mockReturnValue({ response: new Promise((resolve) => (load = resolve)) });
  inspectDevice.mockReturnValue({ response: Promise.resolve(InspectDeviceResponse.create({ device: { device: "drive" }, serialNumber: "SN1" })) });
  render(
    <RouterProvider
      router={createMemoryRouter([{ path: "*", element: <DeviceSettingsBrowser /> }], { initialEntries: ["/settings/devices?device=removed"] })}
    />,
  );
  await waitFor(() => expect(inspectDevice).toHaveBeenCalledExactlyOnceWith({ device: "drive" }));
  await act(async () => load({ value: value() }));
  expect(await screen.findByText(/This saved entry is inactive/)).toBeVisible();
  expect(screen.queryByText(/SN1/)).not.toBeInTheDocument();
});

it("discards late Device details after changing the selected drive", async () => {
  let finish!: (value: InspectDeviceResponse) => void;
  inspectDevice.mockReturnValue({ response: new Promise((resolve) => (finish = resolve)) });
  renderPage(<DeviceSettingsBrowser />);
  await screen.findByText(/Tar settings are inactive for LTFS/);
  await userEvent.click(screen.getByRole("button", { name: /Device details/ }));
  await userEvent.click(screen.getByRole("combobox", { name: "Device" }));
  await userEvent.click(screen.getByRole("option", { name: "removed (Inactive)" }));
  await act(async () => finish(InspectDeviceResponse.create({ device: { device: "drive" }, serialNumber: "late-report" })));
  expect(screen.queryByText("Serial number: late-report")).not.toBeInTheDocument();
  // An entry that is not in service has no drive to ask.
  expect(inspectDevice).toHaveBeenCalledOnce();
});

it("opens Device details when the drive could not be asked, and asks it again on request", async () => {
  inspectDevice.mockReturnValue({ response: Promise.reject(new Error("Device details unavailable")) });
  renderPage(<DeviceSettingsBrowser />);
  expect(await screen.findByText("Device details unavailable")).toBeVisible();
  expect(screen.getByRole("button", { name: /Device details/ })).toHaveAttribute("aria-expanded", "true");
  inspectDevice.mockReturnValue({ response: Promise.resolve(InspectDeviceResponse.create({ device: { device: "drive" }, firmware: "FW1" })) });
  await userEvent.click(screen.getByRole("button", { name: "Refresh device details" }));
  expect(await screen.findByText(/FW1/)).toBeInTheDocument();
  expect(screen.queryByText("Device details unavailable")).not.toBeInTheDocument();
  expect(update).not.toHaveBeenCalled();
});

it("offers Calibration beside the read parameters of an active device and shows a linked device", async () => {
  const router = createMemoryRouter([{ path: "/settings/devices", element: <DeviceSettingsBrowser /> }], {
    initialEntries: ["/settings/devices?device=removed"],
  });
  render(<RouterProvider router={router} />);
  await screen.findByText(/This saved entry is inactive/);
  expect(screen.getByRole("combobox", { name: "Device" })).toHaveTextContent("removed");
  await userEvent.click(screen.getByRole("button", { name: /^Read parameters/ }));
  expect(screen.getByRole("button", { name: "Calibrate…" })).toBeDisabled();
  await userEvent.click(screen.getByRole("combobox", { name: "Device" }));
  await userEvent.click(screen.getByRole("option", { name: "drive" }));
  expect(screen.getByRole("button", { name: "Calibrate…" })).toBeEnabled();
});

it("offers exactly LTFS and Tar, shows an unset format as Tar and stores the chosen format explicitly", async () => {
  const saved = value();
  if (saved.value.oneofKind !== "device" || saved.value.device.devices[0].options.oneofKind !== "tape") throw new Error("Tape settings required");
  saved.value.device.devices[0].options.tape.defaultFormat = undefined;
  get.mockReturnValue({ response: Promise.resolve({ value: saved }) });
  renderPage(<DeviceSettingsBrowser />);
  const format = await screen.findByRole("combobox", { name: "Default Tape format" });
  expect(format).toHaveTextContent("Tar");
  expect(screen.queryByText(/Tar settings are inactive for LTFS/)).not.toBeInTheDocument();
  await userEvent.click(format);
  expect(screen.getAllByRole("option").map((option) => option.textContent)).toEqual(["LTFS", "Tar"]);
  await userEvent.click(screen.getByRole("option", { name: "LTFS" }));
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  await screen.findByText("Settings saved.");
  expect(update.mock.calls[0][0].value.value.device.devices[0].options.tape.defaultFormat).toBe("ltfs_v1");
  await userEvent.click(format);
  await userEvent.click(screen.getByRole("option", { name: "Tar" }));
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  await screen.findByText("Settings saved.");
  expect(update.mock.calls[1][0].value.value.device.devices[0].options.tape.defaultFormat).toBe("tar_pax_v1");
  expect(inspectDevice).toHaveBeenCalledOnce();
});

it.each([
  { name: "pre-LTO-5 densities", codes: [0x44, 0x46], options: ["LTFS (unsupported)", "Tar"], unsupported: true },
  { name: "an LTO-5 density", codes: [0x46, 0x58], options: ["LTFS", "Tar"], unsupported: false },
  { name: "unknown densities", codes: [], options: ["LTFS", "Tar"], unsupported: false },
])("offers LTFS as the default only on a drive that can write it: $name", async ({ codes, options, unsupported }) => {
  // The saved LTFS default stays visible; a drive known to lack LTO-5 or later marks it unsupported.
  inspectDevice.mockReturnValue({
    response: Promise.resolve(
      InspectDeviceResponse.create({
        device: { device: "drive" },
        report: { oneofKind: "tape", tape: TapeDeviceReport.create({ supportedDensityCodes: codes }) },
      }),
    ),
  });
  renderPage(<DeviceSettingsBrowser />);
  await screen.findByText(/^Supported densities:/);
  const reason = "This drive does not support LTFS (needs LTO-5 or later).";
  if (unsupported) {
    expect(screen.getByText(reason)).toBeVisible();
    expect(screen.getByText("Choose Tar before using this default.")).toBeVisible();
  } else {
    expect(screen.queryByText(reason)).not.toBeInTheDocument();
  }
  const format = screen.getByRole("combobox", { name: "Default Tape format" });
  await userEvent.click(format);
  expect(screen.getAllByRole("option").map((option) => option.textContent)).toEqual(options);
  await userEvent.click(screen.getByRole("option", { name: "Tar" }));
  if (!unsupported) return;
  // Once Tar is chosen, the drive offers only Tar.
  await userEvent.click(format);
  expect(screen.getAllByRole("option").map((option) => option.textContent)).toEqual(["Tar"]);
});

it("keeps an unsupported stored format visible with its warning", async () => {
  const saved = value();
  if (saved.value.oneofKind !== "device" || saved.value.device.devices[0].options.oneofKind !== "tape") throw new Error("Tape settings required");
  saved.value.device.devices[0].options.tape.defaultFormat = "ltfs_v0";
  get.mockReturnValue({ response: Promise.resolve({ value: saved }) });
  renderPage(<DeviceSettingsBrowser />);
  expect(await screen.findByText("Choose LTFS or Tar before using this default.")).toBeVisible();
  expect(screen.getByRole("combobox", { name: "Default Tape format" })).toHaveTextContent("ltfs_v0 (unsupported)");
});

it("offers exactly Fixed and Variable record modes, shows unset as Variable and stores the choice", async () => {
  renderPage(<DeviceSettingsBrowser />);
  await screen.findByText(/Tar settings are inactive for LTFS/);
  await userEvent.click(screen.getByRole("button", { name: /Advanced/ }));
  const mode = screen.getByRole("combobox", { name: "Record mode" });
  expect(mode).toHaveTextContent("Variable");
  await userEvent.click(mode);
  expect(screen.getAllByRole("option").map((option) => option.textContent)).toEqual(["Fixed", "Variable"]);
  await userEvent.click(screen.getByRole("option", { name: "Fixed" }));
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  await screen.findByText("Settings saved.");
  expect(update.mock.calls[0][0].value.value.device.devices[0].options.tape.tarFormat).toEqual({
    recordMode: TapeRecordMode.FIXED,
    recordBytes: 262144,
  });
});

it("offers the device list refresh when Device settings fail to load", async () => {
  get.mockReturnValue({ response: Promise.reject(new Error("settings offline")) });
  listDevices.mockReturnValueOnce({ response: Promise.reject(new Error("list offline")) });
  renderPage(<DeviceSettingsBrowser />);
  expect(await screen.findByText(/list offline/)).toBeVisible();
  listDevices.mockReturnValue({ response: Promise.resolve({ devices: [] }) });
  await userEvent.click(screen.getByRole("button", { name: "Refresh devices" }));
  await waitFor(() => expect(listDevices).toHaveBeenCalledTimes(2));
  await waitFor(() => expect(screen.queryByText(/list offline/)).not.toBeInTheDocument());
});
it("keeps the list refresh and the Device guide when no device is configured", async () => {
  get.mockReturnValue({ response: Promise.resolve({ value: SettingsValue.create({ value: { oneofKind: "device", device: DeviceSettings.create() } }) }) });
  listDevices.mockReturnValue({ response: Promise.resolve({ devices: [] }) });
  renderPage(<DeviceSettingsBrowser />);
  await screen.findByText("No device is configured.");
  expect(screen.queryByRole("combobox", { name: "Device" })).not.toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Refresh devices" })).toBeEnabled();
  expect(screen.getByRole("link", { name: "Device guide" })).toBeVisible();
});

it("saves a Disc device's read-back setting, which starts on", async () => {
  listDevices.mockReturnValue({
    response: Promise.resolve({
      devices: [
        { device: "drive", kind: 1, busy: false, detail: "" },
        { device: "/dev/sr0", kind: 2, busy: false, detail: "" },
      ],
    }),
  });
  renderPage(<DeviceSettingsBrowser />);
  await screen.findByText(/Tar settings are inactive for LTFS/);
  await userEvent.click(screen.getByRole("combobox", { name: "Device" }));
  await userEvent.click(screen.getByRole("option", { name: "/dev/sr0" }));

  // A Disc device shows only its read-back setting, on until it is saved off.
  const readBack = await screen.findByRole("checkbox", { name: "Read back after burning" });
  expect(readBack).toBeChecked();
  expect(screen.queryByRole("combobox", { name: "Default Tape format" })).not.toBeInTheDocument();
  // The FORMAT and storage-profile description is Tape-only; the guide link stays.
  expect(screen.queryByText(/Write defaults apply to new FORMAT/)).not.toBeInTheDocument();
  expect(screen.getByRole("link", { name: "Device guide" })).toBeVisible();
  await userEvent.click(readBack);
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  await screen.findByText("Settings saved.");
  const devices = update.mock.calls[0][0].value.value.device.devices;
  expect(devices.find((entry: { device: string }) => entry.device === "/dev/sr0").options).toEqual({ oneofKind: "disc", disc: { readBack: false } });
  expect(inspectDevice).toHaveBeenCalledOnce();
});

it("refuses a tar record size above 4 MiB", async () => {
  renderPage(<DeviceSettingsBrowser />);
  await screen.findByText(/Tar settings are inactive for LTFS/);
  await userEvent.click(screen.getByRole("button", { name: /Advanced/ }));
  const size = screen.getByRole("spinbutton", { name: "Record size (bytes)" });
  fireEvent.change(size, { target: { value: "4194816" } });
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  expect(update).not.toHaveBeenCalled();
  expect(screen.getByText("Record size must be a multiple of 512 bytes between 512 and 4194304 (4 MiB).")).toBeVisible();
  fireEvent.change(size, { target: { value: "4194304" } });
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(update).toHaveBeenCalledOnce());
  expect(update.mock.calls[0][0].value.value.device.devices[0].options.tape.tarFormat.recordBytes).toBe(4194304);
});

it("shows the built-in Compression values, saves only the fields changed and resets each to built-in", async () => {
  const stored = value();
  if (stored.value.oneofKind === "device") {
    stored.value.device.builtinCompression = {
      enabled: false,
      algorithm: "zstd",
      level: CompressionLevel.DEFAULT,
      workers: 8,
      frameSizeMib: 16,
    };
  }
  get.mockReturnValue({ response: Promise.resolve({ value: stored }) });
  renderPage(<DeviceSettingsBrowser />);
  await screen.findByText(/Tar settings are inactive for LTFS/);
  await userEvent.click(screen.getByRole("button", { name: /^Compression.*Off$/ }));
  const enabled = screen.getByRole("checkbox", { name: "Compression" });
  expect(enabled).not.toBeChecked();
  expect(screen.getByRole("combobox", { name: "Algorithm" })).toHaveTextContent("Zstandard");
  expect(screen.getByRole("combobox", { name: "Level" })).toHaveTextContent("Default");
  expect(screen.getByRole("spinbutton", { name: "Workers" })).toHaveAttribute("placeholder", "8");
  expect(screen.getByRole("spinbutton", { name: "Frame size (MiB)" })).toHaveAttribute("placeholder", "16");
  expect(screen.getByText(/\(workers \+ 3\) × 2 × this size in memory/)).toBeVisible();
  expect(screen.getByRole("button", { name: "Reset Compression to built-in" })).toBeDisabled();

  // An invalid worker count or frame size blocks Save; valid ones are stored beside the other changed fields only.
  await userEvent.click(enabled);
  await userEvent.click(screen.getByRole("combobox", { name: "Algorithm" }));
  await userEvent.click(screen.getByRole("option", { name: "LZ4" }));
  fireEvent.change(screen.getByRole("spinbutton", { name: "Workers" }), { target: { value: "300" } });
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  expect(update).not.toHaveBeenCalled();
  expect(screen.getByText("Workers must be a whole number between 1 and 256.")).toBeVisible();
  fireEvent.change(screen.getByRole("spinbutton", { name: "Workers" }), { target: { value: "2" } });
  fireEvent.change(screen.getByRole("spinbutton", { name: "Frame size (MiB)" }), { target: { value: "129" } });
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  expect(update).not.toHaveBeenCalled();
  expect(screen.getByText("Frame size must be a whole number of MiB between 1 and 128.")).toBeVisible();
  fireEvent.change(screen.getByRole("spinbutton", { name: "Frame size (MiB)" }), { target: { value: "4" } });
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  await screen.findByText("Settings saved.");
  const tape = update.mock.calls[0][0].value.value.device.devices[0].options.tape;
  expect(tape.compression).toEqual({ enabled: true, algorithm: "lz4", workers: 2, frameSizeMib: 4 });

  // Reset returns a field to absent, and the last reset leaves no Compression message.
  for (const label of ["Compression", "Algorithm", "Workers", "Frame size (MiB)"]) {
    await userEvent.click(screen.getByRole("button", { name: `Reset ${label} to built-in` }));
  }
  expect(screen.getByRole("checkbox", { name: "Compression" })).not.toBeChecked();
  expect(screen.getByRole("combobox", { name: "Algorithm" })).toHaveTextContent("Zstandard");
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(update).toHaveBeenCalledTimes(2));
  expect(update.mock.calls[1][0].value.value.device.devices[0].options.tape.compression).toBeUndefined();
});
