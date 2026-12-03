import { act, screen, waitFor } from "@testing-library/react";
import { render } from "@/state/test-render";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes, useParams } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import {
  DeviceKind,
  DeviceState,
  Location,
  Media,
  MediaAccess,
  MediaKind,
  PreviewPolicy,
  PreviewSettings,
  ScanResultPolicy,
  ScanSignaturePolicy,
  TapeRecordMode,
} from "@/entity";
import type { InitialScan } from "./scan-input";
import { ScanForm } from "./scan-form";

const { get, mediaList, inspect, listDevices, fileGet, create, capabilities, settings } = vi.hoisted(() => ({
  get: vi.fn(),
  mediaList: vi.fn(),
  inspect: vi.fn(),
  listDevices: vi.fn(),
  fileGet: vi.fn(),
  create: vi.fn(),
  capabilities: vi.fn(),
  settings: vi.fn(),
}));
vi.mock("@/api", () => ({
  locationCli: { get },
  mediaCli: { list: mediaList, inspect, listDevices },
  filesCli: { get: fileGet },
  scanJobCli: { create },
  previewCli: { getCapabilities: capabilities },
  settingsCli: { get: settings },
}));
vi.mock("./catalog-search-select", () => ({
  LocationSearchSelect: ({ onChange }: { onChange: (location: Location) => void }) => (
    <button onClick={() => onChange(Location.create({ id: 2n, name: "New source", rootPath: "/new" }))}>Select new Location</button>
  ),
  MediaSearchSelect: () => null,
}));
vi.mock("./scan-selection-dialog", () => ({ ScanSelectionDialog: () => null }));
const disk = "/dev/disk/by-id/ata-A";
const source = Location.create({ id: 1n, name: "Source", rootPath: "/source" });
const initial = (): InitialScan => ({
  target: { kind: "location", id: "1" },
  explicit: true,
  error: "",
  options: {
    signaturePolicy: ScanSignaturePolicy.KNOWN_ONLY,
    resultPolicy: ScanResultPolicy.REPORT_ONLY,
    previewPolicy: PreviewPolicy.NONE,
    writeSignatureCache: true,
  },
});
const Job = () => <p>Created Job {useParams().id}</p>;
const show = (value = initial()) =>
  render(
    <MemoryRouter initialEntries={["/scan"]}>
      <Routes>
        <Route path="/scan" element={<ScanForm initial={value} />} />
        <Route path="/jobs/:id" element={<Job />} />
      </Routes>
    </MemoryRouter>,
  );
beforeEach(() => {
  vi.resetAllMocks();
  localStorage.clear();
  sessionStorage.clear();
  get.mockReturnValue({ response: Promise.resolve({ location: source }) });
  create.mockReturnValue({ response: Promise.resolve({ job: { id: 43n } }) });
  inspect.mockReturnValue({
    response: Promise.resolve({ identity: "ABC123", fileCount: 0n, media: Media.create({ id: 9n, kind: MediaKind.TAPE, identity: "ABC123" }) }),
  });
  listDevices.mockReturnValue({
    response: Promise.resolve({
      devices: [
        { device: "/dev/nst0", kind: DeviceKind.TAPE, busy: false },
        { device: "/dev/sr0", kind: DeviceKind.DISC, busy: false },
        { device: disk, kind: DeviceKind.VOLUME, busy: false, detail: "", state: DeviceState.USABLE, capacityBytes: 8n << 30n },
      ],
      scriptGroups: [
        { name: "ext4", types: ["hdd"], canFormat: true },
        { name: "btrfs-zoned", types: ["hm-smr"], canFormat: false },
      ],
    }),
  });
  capabilities.mockReturnValue({ response: Promise.resolve({ available: true }) });
  settings.mockReturnValue({ response: Promise.resolve({ value: { value: { oneofKind: "preview", preview: PreviewSettings.create({ enabled: true }) } } }) });
});
afterEach(() => vi.restoreAllMocks());

it("navigates to a created Scan without writing its options to browser storage", async () => {
  show();
  const start = screen.getByRole("button", { name: "Start scan" });
  await waitFor(() => expect(start).toBeEnabled());
  const write = vi.spyOn(Storage.prototype, "setItem");
  await userEvent.click(start);
  await screen.findByText("Created Job 43");
  expect(write).not.toHaveBeenCalled();
  expect(create).toHaveBeenCalledOnce();
});

const deviceInitial = (id: string, options: Partial<InitialScan["options"]> = {}): InitialScan => ({
  ...initial(),
  target: { kind: "device", id },
  options: { ...initial().options, resultPolicy: ScanResultPolicy.UNSPECIFIED, ...options },
});

it("starts a Scan of a Disc drive without a result or signature policy, keeping Previews available", async () => {
  show(deviceInitial("disc:/dev/sr0", { signaturePolicy: ScanSignaturePolicy.FORCE_READ, previewPolicy: PreviewPolicy.MISSING_ONLY }));
  const start = screen.getByRole("button", { name: "Start scan" });
  await waitFor(() => expect(start).toBeEnabled());
  expect(screen.getByRole("combobox", { name: "Source" })).toHaveTextContent("Device");
  expect(screen.getByRole("combobox", { name: "Device" })).toHaveTextContent("/dev/sr0");
  expect(screen.queryByRole("combobox", { name: "Results" })).not.toBeInTheDocument();
  expect(
    screen.getByText("The Scan reads the medium and compares it with the Library. Nothing changes until you review the result and apply it."),
  ).toBeVisible();
  await userEvent.click(screen.getByRole("button", { name: /Advanced/ }));
  expect(screen.queryByRole("combobox", { name: "Signatures" })).not.toBeInTheDocument();
  expect(screen.getByText("Tapes and Discs keep no signature cache, so the Scan reads and checks every file.")).toBeVisible();
  await userEvent.click(start);
  await screen.findByText("Created Job 43");
  const spec = create.mock.calls[0][0].spec;
  expect(spec.target).toMatchObject({ kind: MediaKind.DISC, device: "/dev/sr0", scriptGroup: "" });
  expect(spec).toMatchObject({
    selections: [],
    signaturePolicy: ScanSignaturePolicy.UNSPECIFIED,
    resultPolicy: ScanResultPolicy.UNSPECIFIED,
    previewPolicy: PreviewPolicy.MISSING_ONLY,
  });
});

it("starts a Scan of a Tape drive with Previews off and no signature policy", async () => {
  show(deviceInitial("tape:/dev/nst0"));
  const start = screen.getByRole("button", { name: "Start scan" });
  await waitFor(() => expect(start).toBeEnabled());
  expect(screen.getByRole("combobox", { name: "Previews" })).toHaveAttribute("aria-disabled", "true");
  expect(screen.getByText("Not supported on Tape")).toBeVisible();
  await userEvent.click(start);
  await screen.findByText("Created Job 43");
  const spec = create.mock.calls[0][0].spec;
  expect(spec.target).toMatchObject({ kind: MediaKind.TAPE, device: "/dev/nst0", scriptGroup: "" });
  expect(spec.target.profile).toBeUndefined();
  expect(spec).toMatchObject({
    signaturePolicy: ScanSignaturePolicy.UNSPECIFIED,
    resultPolicy: ScanResultPolicy.UNSPECIFIED,
    previewPolicy: PreviewPolicy.NONE,
  });
});

it("does not start a Tape Scan that asks for Previews", async () => {
  show(deviceInitial("tape:/dev/nst0", { previewPolicy: PreviewPolicy.MISSING_ONLY }));
  await screen.findByText("A Tape cannot generate Previews. Choose another device or turn Previews off.");
  expect(screen.getByRole("button", { name: "Start scan" })).toBeDisabled();
});

it("starts a Scan of a Hard disk with the chosen signature policy, cache and the recommended Script group", async () => {
  inspect.mockReturnValue({ response: Promise.resolve({ identity: "UUID-A", fileCount: 0n, recommendedScriptGroup: "btrfs-zoned" }) });
  show(deviceInitial(`volume:${disk}`, { signaturePolicy: ScanSignaturePolicy.FORCE_READ, writeSignatureCache: false }));
  const start = screen.getByRole("button", { name: "Start scan" });
  await waitFor(() => expect(start).toBeEnabled());
  expect(screen.getByRole("combobox", { name: "Device" })).toHaveTextContent(disk);
  expect(inspect).toHaveBeenCalledWith({ kind: MediaKind.VOLUME, device: disk, identity: undefined });
  await waitFor(() => expect(screen.getByRole("combobox", { name: "Script group" })).toHaveTextContent("btrfs-zoned"));
  await userEvent.click(screen.getByRole("button", { name: /Advanced/ }));
  expect(screen.getByRole("combobox", { name: "Signatures" })).toHaveTextContent("Read every file");
  await userEvent.click(start);
  await screen.findByText("Created Job 43");
  const spec = create.mock.calls[0][0].spec;
  expect(spec.target).toMatchObject({ kind: MediaKind.VOLUME, device: disk, scriptGroup: "btrfs-zoned" });
  expect(spec.target.profile).toBeUndefined();
  expect(spec).toMatchObject({ signaturePolicy: ScanSignaturePolicy.FORCE_READ, resultPolicy: ScanResultPolicy.UNSPECIFIED, writeSignatureCache: false });
});

it("sends the Script group the user chose over the recommended one", async () => {
  inspect.mockReturnValue({ response: Promise.resolve({ identity: "UUID-A", fileCount: 0n, recommendedScriptGroup: "btrfs-zoned" }) });
  show(deviceInitial(`volume:${disk}`));
  await waitFor(() => expect(screen.getByRole("combobox", { name: "Script group" })).toHaveTextContent("btrfs-zoned"));
  await userEvent.click(screen.getByRole("combobox", { name: "Script group" }));
  await userEvent.click(await screen.findByRole("option", { name: /^ext4/ }));
  await userEvent.click(screen.getByRole("button", { name: "Start scan" }));
  await screen.findByText("Created Job 43");
  expect(create.mock.calls[0][0].spec.target).toMatchObject({ kind: MediaKind.VOLUME, device: disk, scriptGroup: "ext4" });
});

it("keeps the Script group of a recreated Scan over the recommended one", async () => {
  inspect.mockReturnValue({ response: Promise.resolve({ identity: "UUID-A", fileCount: 0n, recommendedScriptGroup: "btrfs-zoned" }) });
  show({ ...deviceInitial(`volume:${disk}`), scriptGroup: "ext4" });
  const start = screen.getByRole("button", { name: "Start scan" });
  await waitFor(() => expect(start).toBeEnabled());
  await screen.findByText("UUID-A");
  expect(screen.getByRole("combobox", { name: "Script group" })).toHaveTextContent("ext4");
  await userEvent.click(start);
  await screen.findByText("Created Job 43");
  expect(create.mock.calls[0][0].spec.target).toMatchObject({ kind: MediaKind.VOLUME, device: disk, scriptGroup: "ext4" });
});

it("needs a chosen device and offers the Results choice only for Location and Files", async () => {
  show();
  await waitFor(() => expect(screen.getByRole("button", { name: "Start scan" })).toBeEnabled());
  expect(screen.getByRole("combobox", { name: "Results" })).toBeVisible();
  await userEvent.click(screen.getByRole("combobox", { name: "Source" }));
  await userEvent.click(screen.getByRole("option", { name: "Device" }));
  expect(screen.queryByRole("combobox", { name: "Results" })).not.toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Start scan" })).toBeDisabled();
  await userEvent.click(screen.getByRole("combobox", { name: "Device" }));
  await userEvent.click(await screen.findByRole("option", { name: /ata-A/ }));
  // Two Script groups and none recommended: the user must choose one.
  expect(screen.getByRole("button", { name: "Start scan" })).toBeDisabled();
  await userEvent.click(screen.getByRole("combobox", { name: "Script group" }));
  await userEvent.click(await screen.findByRole("option", { name: /^ext4/ }));
  await userEvent.click(screen.getByRole("button", { name: "Start scan" }));
  await screen.findByText("Created Job 43");
  expect(create.mock.calls[0][0].spec.target).toMatchObject({ kind: MediaKind.VOLUME, device: disk, scriptGroup: "ext4" });
});

it("sends the only configured Script group for a Hard disk without a recommendation", async () => {
  listDevices.mockReturnValue({
    response: Promise.resolve({
      devices: [{ device: disk, kind: DeviceKind.VOLUME, busy: false, detail: "", state: DeviceState.USABLE, capacityBytes: 8n << 30n }],
      scriptGroups: [{ name: "ext4", types: ["hdd"], canFormat: true }],
    }),
  });
  inspect.mockReturnValue({ response: Promise.resolve({ identity: "UUID-A", fileCount: 0n }) });
  show(deviceInitial(`volume:${disk}`));
  const start = screen.getByRole("button", { name: "Start scan" });
  await waitFor(() => expect(start).toBeEnabled());
  expect(screen.getByRole("combobox", { name: "Script group" })).toHaveTextContent("ext4");
  await userEvent.click(start);
  await screen.findByText("Created Job 43");
  expect(create.mock.calls[0][0].spec.target).toMatchObject({ kind: MediaKind.VOLUME, device: disk, scriptGroup: "ext4" });
});

it("keeps a Hard disk Scan unstartable until a Script group resolves", async () => {
  inspect.mockReturnValue({ response: Promise.resolve({ identity: "UUID-A", fileCount: 0n }) });
  show(deviceInitial(`volume:${disk}`));
  await waitFor(() => expect(inspect).toHaveBeenCalled());
  await screen.findByText("UUID-A");
  expect(screen.getByRole("button", { name: "Start scan" })).toBeDisabled();
});

it("opens a Volume Media with a Hard disk to choose", async () => {
  mediaList.mockReturnValue({ response: Promise.resolve({ media: [Media.create({ id: 5n, identity: "VOL-5", kind: MediaKind.VOLUME })] }) });
  show({ ...deviceInitial(""), target: { kind: "media", id: "5" } });
  const start = screen.getByRole("button", { name: "Start scan" });
  await screen.findByRole("combobox", { name: "Device" });
  expect(start).toBeDisabled();
  expect(screen.getByRole("combobox", { name: "Device" })).not.toHaveTextContent("/dev/");
  await userEvent.click(screen.getByRole("combobox", { name: "Device" }));
  await userEvent.click(await screen.findByRole("option", { name: /ata-A/ }));
  await userEvent.click(screen.getByRole("combobox", { name: "Script group" }));
  await userEvent.click(await screen.findByRole("option", { name: /^btrfs-zoned/ }));
  await userEvent.click(start);
  await screen.findByText("Created Job 43");
  expect(create.mock.calls[0][0].spec.target).toMatchObject({ kind: MediaKind.VOLUME, device: disk, scriptGroup: "btrfs-zoned" });
});

it("opens a Disc Media with the sole Disc drive chosen and a Tape Media without a drive when several exist", async () => {
  const disc = Media.create({
    id: 6n,
    identity: "DISC6",
    kind: MediaKind.DISC,
    capabilities: { read: MediaAccess.RANDOM, write: MediaAccess.UNSPECIFIED },
  });
  mediaList.mockReturnValue({ response: Promise.resolve({ media: [disc] }) });
  const view = show({ ...deviceInitial(""), target: { kind: "media", id: "6" } });
  await waitFor(() => expect(screen.getByRole("button", { name: "Start scan" })).toBeEnabled());
  expect(screen.getByRole("combobox", { name: "Device" })).toHaveTextContent("/dev/sr0");
  view.unmount();

  listDevices.mockReturnValue({
    response: Promise.resolve({
      devices: [
        { device: "/dev/nst0", kind: DeviceKind.TAPE, busy: false },
        { device: "/dev/nst1", kind: DeviceKind.TAPE, busy: false },
      ],
      scriptGroups: [],
    }),
  });
  mediaList.mockReturnValue({ response: Promise.resolve({ media: [Media.create({ id: 7n, identity: "TAPE7", kind: MediaKind.TAPE })] }) });
  show({ ...deviceInitial(""), target: { kind: "media", id: "7" } });
  await screen.findByRole("combobox", { name: "Device" });
  expect(screen.getByRole("combobox", { name: "Device" })).not.toHaveTextContent("/dev/nst");
  expect(screen.getByRole("button", { name: "Start scan" })).toBeDisabled();
});

it("reports a Media that is not a Tape, Disc or Volume", async () => {
  mediaList.mockReturnValue({ response: Promise.resolve({ media: [] }) });
  show({ ...deviceInitial(""), target: { kind: "media", id: "8" } });
  await screen.findByText(/Media 8 is no longer available/);
  expect(screen.getByRole("button", { name: "Start scan" })).toBeDisabled();
});

it("keeps the form's draft after failed creation", async () => {
  create.mockImplementationOnce(() => ({ response: Promise.reject(new Error("Creation offline")) }));
  show();
  const start = screen.getByRole("button", { name: "Start scan" });
  await waitFor(() => expect(start).toBeEnabled());
  await userEvent.click(screen.getByRole("button", { name: /Advanced/ }));
  await userEvent.click(screen.getByRole("combobox", { name: "Signatures" }));
  await userEvent.click(screen.getByRole("option", { name: "Read every file" }));
  const write = vi.spyOn(Storage.prototype, "setItem");
  await userEvent.click(start);
  await screen.findByText("Creation offline");
  expect(write).not.toHaveBeenCalled();
  expect(screen.getByRole("combobox", { name: "Signatures" })).toHaveTextContent("Read every file");
  expect(start).toBeEnabled();
});

it("does not overwrite a manually chosen Location after cancellation", async () => {
  let complete!: (reply: unknown) => void;
  get.mockReturnValueOnce({
    response: new Promise((resolve) => {
      complete = resolve;
    }),
  });
  show({ ...initial(), target: { kind: "location", id: "1" } });
  const signal = get.mock.calls[0][1].abort as AbortSignal;
  await userEvent.click(screen.getByRole("button", { name: "Select new Location" }));
  expect(signal.aborted).toBe(true);
  await act(async () => complete({ location: source }));
  await userEvent.click(screen.getByRole("button", { name: "Start scan" }));
  await screen.findByText("Created Job 43");
  expect(create.mock.calls[0][0].spec.selections[0].target).toEqual({ oneofKind: "location", location: { locationId: 2n, path: "" } });
});

it("keeps signature tuning folded with an effective summary", async () => {
  show();
  await waitFor(() => expect(screen.getByRole("button", { name: "Start scan" })).toBeEnabled());
  expect(screen.getByRole("combobox", { name: "Results" })).toBeVisible();
  expect(screen.getByRole("combobox", { name: "Previews" })).toBeVisible();
  expect(screen.queryByRole("combobox", { name: "Signatures" })).not.toBeInTheDocument();
  expect(screen.getByRole("button", { name: /Advanced/ })).toHaveTextContent("Reuse known signatures only");
  expect(screen.getByText(/Selected reads and Preview generation still run/)).toBeVisible();
  await userEvent.click(screen.getByRole("button", { name: "Start scan" }));
  expect(create).toHaveBeenCalledWith(expect.objectContaining({ spec: expect.objectContaining({ signaturePolicy: ScanSignaturePolicy.KNOWN_ONLY }) }));
});
it("submits the signature cache choice for reading policies", async () => {
  const input = initial();
  input.options.signaturePolicy = ScanSignaturePolicy.FILL_MISSING;
  show(input);
  await waitFor(() => expect(screen.getByRole("button", { name: "Start scan" })).toBeEnabled());
  await userEvent.click(screen.getByRole("button", { name: /Advanced/ }));
  const cache = screen.getByRole("checkbox", { name: "Write signature cache" });
  expect(cache).toBeChecked();
  await userEvent.click(cache);
  expect(screen.getByRole("button", { name: /Advanced/ })).toHaveTextContent("Read new and changed files · No signature cache");
  await userEvent.click(screen.getByRole("button", { name: "Start scan" }));
  await screen.findByText("Created Job 43");
  expect(create).toHaveBeenCalledWith(expect.objectContaining({ spec: expect.objectContaining({ writeSignatureCache: false }) }));
});
it("disables the signature cache choice where the Scan writes no cache", async () => {
  const input = initial();
  input.options.writeSignatureCache = false;
  show(input);
  await waitFor(() => expect(screen.getByRole("button", { name: "Start scan" })).toBeEnabled());
  await userEvent.click(screen.getByRole("button", { name: /Advanced/ }));
  // Known-only reuse never reads, so the choice is kept but not shown as active.
  expect(screen.getByRole("checkbox", { name: "Write signature cache" })).toBeDisabled();
  expect(screen.getByRole("button", { name: /Advanced/ })).not.toHaveTextContent("No signature cache");
  await userEvent.click(screen.getByRole("combobox", { name: "Signatures" }));
  await userEvent.click(screen.getByRole("option", { name: "Read every file" }));
  expect(screen.getByRole("checkbox", { name: "Write signature cache" })).toBeEnabled();
  expect(screen.getByRole("checkbox", { name: "Write signature cache" })).not.toBeChecked();
});
it("explains known-only Preview skips and changes policy only on request", async () => {
  const input = initial();
  input.options.previewPolicy = PreviewPolicy.MISSING_ONLY;
  show(input);
  await waitFor(() => expect(screen.getByRole("button", { name: "Start scan" })).toBeEnabled());
  expect(screen.getByText(/Preview generation skips files whose signatures are unknown/)).toBeVisible();
  expect(screen.getByRole("button", { name: /Advanced/ })).toHaveTextContent("Reuse known signatures only");
  await userEvent.click(screen.getByRole("button", { name: "Read new and changed files" }));
  expect(screen.queryByText(/Preview generation skips files whose signatures are unknown/)).not.toBeInTheDocument();
  await userEvent.click(screen.getByRole("button", { name: "Start scan" }));
  expect(create).toHaveBeenCalledWith(
    expect.objectContaining({
      spec: expect.objectContaining({ signaturePolicy: ScanSignaturePolicy.FILL_MISSING, previewPolicy: PreviewPolicy.MISSING_ONLY }),
    }),
  );
});
it("retries a failed Preview lookup in place without changing the Scan selection", async () => {
  const input = initial();
  input.options.previewPolicy = PreviewPolicy.REGENERATE_ALL;
  capabilities.mockReturnValueOnce({ response: Promise.reject(new Error("Temporary Preview failure")) });
  show(input);
  await screen.findByText(/Temporary Preview failure/);
  expect(screen.queryByRole("link", { name: "Settings" })).not.toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Start scan" })).toBeDisabled();
  await userEvent.click(screen.getByRole("button", { name: "Retry" }));
  await waitFor(() => expect(screen.getByRole("button", { name: "Start scan" })).toBeEnabled());
  expect(screen.getByRole("combobox", { name: "Previews" })).toHaveTextContent("Regenerate all");
  await userEvent.click(screen.getByRole("button", { name: "Start scan" }));
  expect(create).toHaveBeenCalledWith(
    expect.objectContaining({
      spec: expect.objectContaining({
        selections: [expect.objectContaining({ target: { oneofKind: "location", location: { locationId: 1n, path: "" } } })],
        previewPolicy: PreviewPolicy.REGENERATE_ALL,
      }),
    }),
  );
});

const unrecorded = () => inspect.mockReturnValue({ response: Promise.resolve({ identity: "ABC123", fileCount: 0n }) });
const keyValue = "v1:" + "ab".repeat(32);

it("asks for how to read a Tape without a Library record and sends exactly those values", async () => {
  unrecorded();
  show(deviceInitial("tape:/dev/nst0"));
  const start = screen.getByRole("button", { name: "Start scan" });
  await screen.findByText("ABC123");
  expect(inspect).toHaveBeenCalledWith({ kind: MediaKind.TAPE, device: "/dev/nst0", identity: undefined });
  expect(start).toBeDisabled();
  await userEvent.click(screen.getByRole("combobox", { name: /Tape format/ }));
  await userEvent.click(screen.getByRole("option", { name: "Tar" }));
  expect(start).toBeDisabled();
  await userEvent.click(screen.getByRole("combobox", { name: /Record mode/ }));
  await userEvent.click(screen.getByRole("option", { name: "Fixed" }));
  await userEvent.type(screen.getByLabelText(/Record size/), "262144");
  expect(start).toBeDisabled();
  await userEvent.type(screen.getByLabelText(/Encryption key/), "v1:zz");
  expect(screen.getByText("The key is v1: followed by 64 hex digits.")).toBeVisible();
  expect(start).toBeDisabled();
  await userEvent.clear(screen.getByLabelText(/Encryption key/));
  await userEvent.type(screen.getByLabelText(/Encryption key/), keyValue);
  expect(screen.getByLabelText(/Encryption key/)).toHaveAttribute("type", "password");
  expect(start).toBeEnabled();
  const write = vi.spyOn(Storage.prototype, "setItem");
  await userEvent.click(start);
  await screen.findByText("Created Job 43");
  const target = create.mock.calls[0][0].spec.target;
  expect(target).toMatchObject({ kind: MediaKind.TAPE, device: "/dev/nst0" });
  expect(target.profile.kind).toEqual({
    oneofKind: "tape",
    tape: { format: { oneofKind: "tar", tar: { recordMode: TapeRecordMode.FIXED, recordBytes: 262144 } }, encryptionKey: keyValue },
  });
  expect(write.mock.calls.some((call) => JSON.stringify(call).includes(keyValue))).toBe(false);
  expect(localStorage.length + sessionStorage.length).toBe(0);
});

it("starts an LTFS read of a Tape without a Library record and without a key", async () => {
  unrecorded();
  show(deviceInitial("tape:/dev/nst0"));
  await screen.findByText("ABC123");
  await userEvent.click(screen.getByRole("combobox", { name: /Tape format/ }));
  await userEvent.click(screen.getByRole("option", { name: "LTFS" }));
  expect(screen.queryByLabelText(/Record size/)).not.toBeInTheDocument();
  const start = screen.getByRole("button", { name: "Start scan" });
  expect(start).toBeEnabled();
  await userEvent.click(start);
  await screen.findByText("Created Job 43");
  expect(create.mock.calls[0][0].spec.target.profile.kind).toEqual({ oneofKind: "tape", tape: { format: { oneofKind: "ltfs", ltfs: {} }, encryptionKey: "" } });
});

it("asks nothing for a Tape with a Library record", async () => {
  show(deviceInitial("tape:/dev/nst0"));
  const start = screen.getByRole("button", { name: "Start scan" });
  await waitFor(() => expect(start).toBeEnabled());
  expect(screen.queryByRole("combobox", { name: /Tape format/ })).not.toBeInTheDocument();
  expect(screen.queryByLabelText(/Encryption key/)).not.toBeInTheDocument();
  await userEvent.click(start);
  await screen.findByText("Created Job 43");
  expect(create.mock.calls[0][0].spec.target).toMatchObject({ kind: MediaKind.TAPE, device: "/dev/nst0" });
  expect(create.mock.calls[0][0].spec.target.profile).toBeUndefined();
});

it("retries a failed inspection and keeps a prefilled format without a key", async () => {
  inspect.mockReturnValueOnce({ response: Promise.reject(new Error("drive busy")) });
  unrecorded();
  show({
    ...deviceInitial("tape:/dev/nst0"),
    tapeRead: { format: "tar_pax_v1", options: { recordMode: TapeRecordMode.VARIABLE, recordBytes: 524288 }, key: "" },
  });
  await screen.findByText("drive busy");
  expect(screen.getByRole("button", { name: "Start scan" })).toBeEnabled();
  expect(screen.queryByLabelText(/Encryption key/)).not.toBeInTheDocument();
  await userEvent.click(screen.getByRole("button", { name: "Retry" }));
  await screen.findByText("ABC123");
  expect(screen.getByRole("combobox", { name: /Tape format/ })).toHaveTextContent("Tar");
  expect(screen.getByLabelText(/Encryption key/)).toHaveValue("");
  expect(screen.getByRole("button", { name: "Start scan" })).toBeDisabled();
});

it("keeps a Tape Scan creatable while inspecting and when the inspection reports no identity", async () => {
  let resolve!: (value: unknown) => void;
  inspect.mockReturnValueOnce({ response: new Promise((done) => (resolve = done)) });
  show(deviceInitial("tape:/dev/nst0"));
  const start = screen.getByRole("button", { name: "Start scan" });
  await waitFor(() => expect(start).toBeEnabled());
  expect(screen.queryByRole("combobox", { name: /Tape format/ })).not.toBeInTheDocument();
  await act(async () => resolve({ identity: "", fileCount: 0n }));
  expect(screen.queryByRole("combobox", { name: /Tape format/ })).not.toBeInTheDocument();
  expect(start).toBeEnabled();
  await userEvent.click(start);
  await screen.findByText("Created Job 43");
  expect(create.mock.calls[0][0].spec.target).toMatchObject({ kind: MediaKind.TAPE, device: "/dev/nst0" });
  expect(create.mock.calls[0][0].spec.target.profile).toBeUndefined();
});
