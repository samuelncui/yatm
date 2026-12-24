import type { ReactNode } from "react";

import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";

import {
  CompressionLevel,
  CompressionOptions,
  DeviceKind,
  DeviceSettings,
  DeviceState,
  SettingsValue,
  InspectDeviceRequest,
  MediaProfile,
  type ArchiveMediaTarget,
  type DiskSignature,
  InspectDeviceResponse,
  TapeRecordMode,
  TapeDeviceSettings,
  ArchiveWriteMode,
  Job,
  JobKind,
  JobPhase,
  JobStatus,
  Media,
  MediaKind,
} from "@/entity";

const { deviceList, mediaInspect, mediaList, writeMedia, settingsGet, deviceInspect, getProgress } = vi.hoisted(() => ({
  getProgress: vi.fn(),
  deviceList: vi.fn(),
  settingsGet: vi.fn(),
  deviceInspect: vi.fn(),
  mediaInspect: vi.fn(),
  mediaList: vi.fn(),
  writeMedia: vi.fn(),
}));

vi.mock("@/api", async (importOriginal) => ({
  volumeSpaceLabel: (await importOriginal<typeof import("@/api")>()).volumeSpaceLabel,
  mediaCli: { listDevices: deviceList, inspect: mediaInspect, list: mediaList, inspectDevice: deviceInspect },
  settingsCli: { get: settingsGet },
  archiveJobCli: { writeMedia, getProgress },
}));

vi.mock("react-router", () => ({
  Link: ({ children }: { children?: ReactNode }) => <span>{children}</span>,
  useLocation: () => ({ pathname: "/jobs", search: "" }),
}));

import { WriteMediaDialog } from "@/components/archive-media-dialog";
import { RefreshContext } from "./job-list-state";
import { tapeProfile } from "@/test/media-profile";

/** The server's built-in Compression values: off, Zstandard, the default level, four workers and 16 MiB frames. */
const builtinCompression = CompressionOptions.create({ enabled: false, algorithm: "zstd", level: CompressionLevel.DEFAULT, workers: 4, frameSizeMib: 16 });
const deviceSettings = (init: Parameters<typeof DeviceSettings.create>[0] = {}) => DeviceSettings.create({ builtinCompression, ...init });

const call = <T,>(response: T) => ({ response: Promise.resolve(response) });
const registeredDetail = 'Tape already exists in the Library; delete its Media metadata explicitly before formatting, barcode="ABC123"';
/** The tar record options a Tape write target states. */
const tarOf = (target?: ArchiveMediaTarget) => {
  const kind = target?.profile?.kind;
  return kind?.oneofKind === "tape" && kind.tape.format.oneofKind === "tar" ? kind.tape.format.tar : undefined;
};
const ltfsProfile = MediaProfile.create({ kind: { oneofKind: "tape", tape: { format: { oneofKind: "ltfs", ltfs: {} }, encryptionKey: "" } } });
const tarProfile = (tar: { recordMode: TapeRecordMode; recordBytes: number }) =>
  MediaProfile.create({ kind: { oneofKind: "tape", tape: { format: { oneofKind: "tar", tar }, encryptionKey: "" } } });
/** Answers the requested tar write the way the server does for one optionally registered barcode. */
const serverVerdict =
  ({ registered, writeDetail = "" }: { registered?: Media; writeDetail?: string } = {}) =>
  ({ writeTarget }: InspectDeviceRequest) => {
    if (!writeTarget) return call(InspectDeviceResponse.create());
    const exists = registered?.identity === writeTarget.identity;
    const options = tarOf(writeTarget);
    const detail =
      writeDetail ||
      (writeTarget.mode === ArchiveWriteMode.FORMAT && (!options?.recordMode || options.recordBytes === undefined)
        ? "tar FORMAT requires record_mode and record_bytes"
        : "") ||
      (writeTarget.mode === ArchiveWriteMode.FORMAT && exists ? registeredDetail : "") ||
      (writeTarget.mode === ArchiveWriteMode.APPEND && !exists ? "APPEND requires available registered Tape Media" : "");
    return call(InspectDeviceResponse.create({ writable: !detail, writeDetail: detail }));
  };
const job = Job.create({
  id: 20n,
  kind: JobKind.ARCHIVE,
  status: JobStatus.READY,
  phase: JobPhase.UNSPECIFIED,
});

/** Device settings saving one default format for /dev/nst0, or none. */
const deviceDefaults = (defaultFormat?: string) =>
  call({
    value: SettingsValue.create({
      value: {
        oneofKind: "device",
        device: deviceSettings(
          defaultFormat ? { devices: [{ device: "/dev/nst0", options: { oneofKind: "tape", tape: TapeDeviceSettings.create({ defaultFormat }) } }] } : {},
        ),
      },
    }),
  });

beforeEach(() => {
  // Most cases exercise the LTFS cartridge flow, so the drive saves LTFS; unset defaults use Tar.
  settingsGet.mockReset().mockReturnValue(deviceDefaults("ltfs_v1"));
  deviceInspect.mockReset();
  deviceList.mockReset();
  mediaInspect.mockReset();
  mediaList.mockReset();
  writeMedia.mockReset();
  // These Jobs archive files and have no default Media series.
  getProgress.mockReset().mockReturnValue(call({}));
  deviceList.mockReturnValue(call({ scriptGroups: [], devices: [{ device: "/dev/nst0", busy: false, detail: "", kind: 1 }] }));
  mediaList.mockReturnValue(call({ media: [] }));
  writeMedia.mockReturnValue(call({}));
});

const disk = "/dev/disk/by-id/ata-A";
const diskIdentity = "11111111-1111-1111-1111-111111111111";
const hardDisk = (device: string, state = DeviceState.USABLE, detail = "") => ({
  device,
  busy: false,
  detail,
  kind: DeviceKind.VOLUME,
  state,
  capacityBytes: 1n << 30n,
});
/** Two Hard disks and Script groups, and the inspection of the usable one. */
const useHardDisk = ({
  media,
  recommended = "btrfs-zoned",
  identity = diskIdentity,
  signatures = [],
  defaultName = "",
}: { media?: Media; recommended?: string; identity?: string; signatures?: DiskSignature[]; defaultName?: string } = {}) => {
  deviceList.mockReturnValue(
    call({
      devices: [hardDisk(disk), hardDisk("/dev/disk/by-id/ata-B", DeviceState.MOUNTED_ELSEWHERE, "mounted at /mnt/b")],
      scriptGroups: [
        { name: "ext4", types: ["hdd"], canFormat: true },
        { name: "btrfs-zoned", types: ["hm-smr"], canFormat: false },
        { name: "xfs-ssd", types: ["ssd"], canFormat: true },
      ],
    }),
  );
  mediaInspect.mockReturnValue(
    call({
      identity,
      fileCount: 0n,
      media,
      profile: { type: "hdd", serialNumber: "SER-1", label: "BACKUP", kind: { oneofKind: "volume", volume: { sequentialWrite: false } } },
      recommendedScriptGroup: recommended,
      signatures,
      defaultName,
    }),
  );
};
const chooseHardDisk = async () => {
  await userEvent.click(await screen.findByRole("combobox", { name: "Hard disk" }));
  await userEvent.click(screen.getByRole("option", { name: /ata-A/ }));
  await waitFor(() => expect(mediaInspect).toHaveBeenCalled());
  await screen.findByRole("combobox", { name: "Script group" });
  await waitFor(() => expect(screen.queryByText("Inspecting Media…")).not.toBeInTheDocument());
};

describe("WriteMediaDialog", () => {
  it("keeps a failed device list unknown and refreshes without cartridge inspection", async () => {
    deviceList.mockImplementationOnce(() => ({ response: Promise.reject(new Error("Device list offline")) }));
    render(<WriteMediaDialog job={job} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
    await userEvent.click(screen.getByRole("option", { name: "Tape" }));
    expect(await screen.findByText("Device list offline")).toBeInTheDocument();
    expect(screen.queryByText("No Tape drive is configured.")).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Refresh devices" }));
    await waitFor(() => expect(screen.queryByText("Device list offline")).not.toBeInTheDocument());
    expect(mediaInspect).not.toHaveBeenCalled();
    expect(screen.getByRole("button", { name: "Start archive" })).toBeDisabled();
  });

  it("clears an unavailable selection without inspecting the new sole available device", async () => {
    mediaInspect.mockReturnValue(call({ identity: "" }));
    render(<WriteMediaDialog job={job} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
    await userEvent.click(screen.getByRole("option", { name: "Tape" }));
    await waitFor(() => expect(mediaInspect).toHaveBeenCalledOnce());
    deviceList.mockReturnValue(call({ scriptGroups: [], devices: [{ device: "replacement-drive", busy: false, detail: "", kind: 1 }] }));
    await userEvent.click(screen.getByRole("button", { name: "Refresh devices" }));
    await waitFor(() => expect(screen.queryByRole("textbox", { name: "Tape barcode" })).not.toBeInTheDocument());
    expect(mediaInspect).toHaveBeenCalledOnce();
    expect(screen.getByRole("button", { name: "Start archive" })).toBeDisabled();
  });

  it("offers Disc storage but keeps Disc devices out of the Tape device choice", async () => {
    deviceList.mockReturnValue(
      call({
        scriptGroups: [],
        devices: [
          { device: "/dev/nst0", busy: false, detail: "", kind: DeviceKind.TAPE },
          { device: "disc-drive", busy: false, detail: "", kind: DeviceKind.DISC },
        ],
      }),
    );
    mediaInspect.mockReturnValue(call({ identity: "" }));
    render(<WriteMediaDialog job={job} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
    expect(await screen.findByRole("option", { name: "Disc" })).toBeInTheDocument();
    await userEvent.click(screen.getByRole("option", { name: "Tape" }));
    await userEvent.click(await screen.findByRole("combobox", { name: "Tape device" }));
    expect(screen.getByRole("option", { name: "/dev/nst0" })).toBeInTheDocument();
    expect(screen.queryByRole("option", { name: "disc-drive" })).not.toBeInTheDocument();
  });

  it("auto-selects the sole available drive while busy devices remain visible", async () => {
    deviceList.mockReturnValue(
      call({
        scriptGroups: [],
        devices: [
          { device: "busy-drive", busy: true, detail: "Archive owns the device", kind: 1 },
          { device: "/dev/nst0", busy: false, detail: "", kind: 1 },
        ],
      }),
    );
    mediaInspect.mockReturnValue(call({ identity: "" }));
    render(<WriteMediaDialog job={job} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
    await userEvent.click(screen.getByRole("option", { name: "Tape" }));
    await waitFor(() => expect(mediaInspect).toHaveBeenCalledOnce());
    expect(mediaInspect).toHaveBeenCalledWith({ kind: MediaKind.TAPE, device: "/dev/nst0", identity: undefined });
    await userEvent.click(screen.getByRole("combobox", { name: "Tape device" }));
    expect(screen.getByRole("option", { name: "busy-drive · Archive owns the device" })).toHaveAttribute("aria-disabled", "true");
  });

  it("ignores storage responses from a cancelled opening", async () => {
    let finishDevices!: (value: { scriptGroups: never[]; devices: { device: string; busy: boolean; detail: string; kind: number }[] }) => void;
    deviceList.mockReturnValueOnce({ response: new Promise((resolve) => (finishDevices = resolve)) });
    render(<WriteMediaDialog job={job} />);

    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await userEvent.click(screen.getByRole("button", { name: "Cancel" }));
    await act(async () => {
      finishDevices({ scriptGroups: [], devices: [{ device: "old-drive", busy: false, detail: "", kind: 1 }] });
    });
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
    await userEvent.click(screen.getByRole("option", { name: "Tape" }));
    expect(await screen.findByRole("combobox", { name: "Tape device" })).toHaveTextContent("/dev/nst0");
  });

  it("closes after starting Archive even when the Job list cannot refresh", async () => {
    const refresh = vi.fn().mockRejectedValue(new Error("Catalog offline"));
    useHardDisk();
    render(
      <RefreshContext.Provider value={refresh}>
        <WriteMediaDialog job={job} />
      </RefreshContext.Provider>,
    );

    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await chooseHardDisk();
    await userEvent.click(screen.getByRole("button", { name: "Start archive" }));

    await waitFor(() => expect(refresh).toHaveBeenCalledOnce());
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(writeMedia).toHaveBeenCalledOnce();
  });

  it("formats a new Tape using the identity read from the device", async () => {
    mediaInspect.mockReturnValue(call({ identity: "ABC001", fileCount: 0n }));
    render(<WriteMediaDialog job={job} />);

    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
    await userEvent.click(screen.getByRole("option", { name: "Tape" }));
    expect(await screen.findByDisplayValue("ABC001")).toBeDisabled();
    await userEvent.type(screen.getByRole("textbox", { name: "Tape Name" }), "New Tape");
    await userEvent.type(screen.getByRole("textbox", { name: "Confirm FORMAT barcode" }), "ABC001");
    await userEvent.click(screen.getByRole("button", { name: "Start archive" }));

    await waitFor(() =>
      expect(writeMedia).toHaveBeenCalledWith(
        expect.objectContaining({
          id: 20n,
          target: expect.objectContaining({
            kind: MediaKind.TAPE,
            device: "/dev/nst0",
            identity: "ABC001",
            name: "New Tape",
            mode: ArchiveWriteMode.FORMAT,
            profile: ltfsProfile,
          }),
        }),
      ),
    );
  });

  it("shows the readinfo script's suggested name as the Tape Name placeholder", async () => {
    mediaInspect.mockReturnValue(call({ identity: "ABC001", fileCount: 0n, defaultName: "LTO-8 S/N 12345" }));
    render(<WriteMediaDialog job={job} />);

    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
    await userEvent.click(screen.getByRole("option", { name: "Tape" }));
    expect(await screen.findByDisplayValue("ABC001")).toBeDisabled();
    expect(screen.getByRole("textbox", { name: "Tape Name" })).toHaveAttribute("placeholder", "LTO-8 S/N 12345");
  });

  it("formats a new Tape without a name, which the barcode then names", async () => {
    mediaInspect.mockReturnValue(call({ identity: "ABC001", fileCount: 0n }));
    render(<WriteMediaDialog job={job} />);

    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
    await userEvent.click(screen.getByRole("option", { name: "Tape" }));
    expect(await screen.findByDisplayValue("ABC001")).toBeDisabled();
    expect(screen.getByRole("textbox", { name: "Tape Name" })).toHaveAttribute("placeholder", "ABC001");
    await userEvent.type(screen.getByRole("textbox", { name: "Confirm FORMAT barcode" }), "ABC001");
    await waitFor(() => expect(screen.getByRole("button", { name: "Start archive" })).toBeEnabled());
    await userEvent.click(screen.getByRole("button", { name: "Start archive" }));

    await waitFor(() =>
      expect(writeMedia).toHaveBeenCalledWith(
        expect.objectContaining({
          target: expect.objectContaining({ kind: MediaKind.TAPE, identity: "ABC001", name: "", mode: ArchiveWriteMode.FORMAT }),
        }),
      ),
    );
  });

  it("formats with a checked user barcode when the cartridge memory barcode is empty", async () => {
    mediaInspect.mockImplementation((request: { identity?: string }) => call({ identity: request.identity ?? "", fileCount: 0n }));
    render(<WriteMediaDialog job={job} />);

    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
    await userEvent.click(screen.getByRole("option", { name: "Tape" }));
    const barcode = await screen.findByRole("textbox", { name: "Tape barcode" });
    expect(screen.getByRole("button", { name: "Start archive" })).toBeDisabled();
    await userEvent.type(barcode, "abc001");
    await userEvent.click(screen.getByRole("button", { name: "Check Tape" }));
    const name = await screen.findByRole("textbox", { name: "Tape Name" });
    const checkedBarcode = screen.getByRole("textbox", { name: "Tape barcode" });
    expect(checkedBarcode).toHaveValue("ABC001");
    expect(checkedBarcode).toBeDisabled();
    expect(screen.queryByRole("button", { name: "Check Tape" })).not.toBeInTheDocument();
    expect(mediaInspect).toHaveBeenLastCalledWith({ kind: MediaKind.TAPE, device: "/dev/nst0", identity: "ABC001" });
    await userEvent.type(name, "New Tape");
    await userEvent.type(screen.getByRole("textbox", { name: "Confirm FORMAT barcode" }), "ABC001");
    expect(writeMedia).not.toHaveBeenCalled();
    await waitFor(() => expect(screen.getByRole("button", { name: "Start archive" })).toBeEnabled());

    await userEvent.click(screen.getByRole("button", { name: "Start archive" }));
    await waitFor(() =>
      expect(writeMedia).toHaveBeenCalledExactlyOnceWith({
        id: 20n,
        target: {
          kind: MediaKind.TAPE,
          device: "/dev/nst0",
          identity: "ABC001",
          name: "New Tape",
          mode: ArchiveWriteMode.FORMAT,
          profile: ltfsProfile,
          compression: builtinCompression,
          scriptGroup: "",
        },
      }),
    );
  });

  it.each(["ABC/23", "ABC12", "ABC1234"])("rejects invalid manual barcode %s", async (value) => {
    mediaInspect.mockReturnValue(call({ identity: "", fileCount: 0n }));
    render(<WriteMediaDialog job={job} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
    await userEvent.click(screen.getByRole("option", { name: "Tape" }));
    await userEvent.type(await screen.findByRole("textbox", { name: "Tape barcode" }), value);
    expect(screen.getByRole("button", { name: "Check Tape" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Start archive" })).toBeDisabled();
    expect(writeMedia).not.toHaveBeenCalled();
    expect(mediaInspect).toHaveBeenCalledOnce();
  });

  it.each(["probe error", "mismatched barcode", "registered Media"])("blocks manual FORMAT after %s", async (result) => {
    mediaInspect.mockReturnValueOnce(call({ identity: "", fileCount: 0n }));
    if (result === "probe error") mediaInspect.mockImplementation(() => ({ response: Promise.reject(new Error("Tape probe failed")) }));
    else if (result === "mismatched barcode") mediaInspect.mockReturnValue(call({ identity: "XYZ789", fileCount: 0n }));
    else
      mediaInspect.mockImplementation((request: { identity?: string }) =>
        call({
          identity: request.identity ?? "",
          fileCount: 0n,
          media: Media.create({
            id: 7n,
            kind: MediaKind.TAPE,
            identity: request.identity,
            profile: { kind: { oneofKind: "tape", tape: tapeProfile("ltfs_v1") } },
          }),
        }),
      );
    render(<WriteMediaDialog job={job} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
    await userEvent.click(screen.getByRole("option", { name: "Tape" }));
    await userEvent.type(await screen.findByRole("textbox", { name: "Tape barcode" }), "ABC001");
    await userEvent.click(screen.getByRole("button", { name: "Check Tape" }));
    await waitFor(() => expect(mediaInspect).toHaveBeenCalledTimes(2));
    expect(mediaInspect).toHaveBeenLastCalledWith({ kind: MediaKind.TAPE, device: "/dev/nst0", identity: "ABC001" });
    if (result === "probe error") expect(await screen.findByText("Tape probe failed")).toBeInTheDocument();
    else if (result === "mismatched barcode") expect(await screen.findByText(/Tape barcode does not match/)).toBeInTheDocument();
    else expect(await screen.findByText(/0 files · 0 B written/)).toBeInTheDocument();
    if (result !== "registered Media") expect(screen.getByRole("button", { name: "Start archive" })).toBeDisabled();
    expect(screen.queryByRole("textbox", { name: "Tape Name" })).not.toBeInTheDocument();
    expect(screen.queryByText(/The Tape will be formatted before writing/)).not.toBeInTheDocument();
    expect(writeMedia).not.toHaveBeenCalled();
    if (result === "registered Media") {
      expect(screen.getByRole("textbox", { name: "Tape barcode" })).toHaveValue("ABC001");
      expect(screen.getByRole("textbox", { name: "Tape barcode" })).toBeDisabled();
      await userEvent.click(screen.getByRole("button", { name: "Start archive" }));
      await waitFor(() =>
        expect(writeMedia).toHaveBeenCalledExactlyOnceWith({
          id: 20n,
          target: {
            kind: MediaKind.TAPE,
            device: "/dev/nst0",
            identity: "ABC001",
            name: "",
            mode: ArchiveWriteMode.APPEND,
            compression: builtinCompression,
            scriptGroup: "",
          },
        }),
      );
    }
  });

  it("appends to an existing ltfs_v1 Tape", async () => {
    const existing = Media.create({
      id: 7n,
      kind: MediaKind.TAPE,
      identity: "ABC001",
      name: "Existing Tape",
      profile: { kind: { oneofKind: "tape", tape: tapeProfile("ltfs_v1", { encryptionKey: "key" }) } },
      createdAtNs: 10000000000n,
      writtenBytes: 1024n,
    });
    mediaInspect.mockReturnValue(call({ identity: "ABC001", fileCount: 12n, lastWriteTime: 20n, media: existing }));
    render(<WriteMediaDialog job={job} />);

    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
    await userEvent.click(screen.getByRole("option", { name: "Tape" }));
    expect(await screen.findByText(/12 files/)).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Start archive" }));
    await waitFor(() =>
      expect(writeMedia).toHaveBeenCalledWith(
        expect.objectContaining({
          target: expect.objectContaining({ kind: MediaKind.TAPE, identity: "ABC001", mode: ArchiveWriteMode.APPEND }),
        }),
      ),
    );
    expect(writeMedia.mock.calls[0][0].target.profile).toBeUndefined();
  });

  it("writes to a Hard disk whose Volume is in the Library, with the recommended Script group", async () => {
    useHardDisk({ media: Media.create({ id: 8n, kind: MediaKind.VOLUME, identity: diskIdentity, name: "Offline HDD", capacityBytes: 1024n }) });
    render(<WriteMediaDialog job={job} />);

    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    expect(screen.getByRole("combobox", { name: "Storage type" })).toHaveTextContent("Volume");
    await userEvent.click(await screen.findByRole("combobox", { name: "Hard disk" }));
    expect(screen.getByRole("option", { name: /ata-B.*mounted at \/mnt\/b/ })).toHaveAttribute("aria-disabled", "true");
    await userEvent.click(screen.getByRole("option", { name: /ata-A/ }));
    expect(mediaInspect).toHaveBeenCalledExactlyOnceWith({ kind: MediaKind.VOLUME, device: disk, identity: undefined });
    expect(await screen.findByText("Offline HDD")).toBeInTheDocument();
    expect(screen.getByText("Type: hdd")).toBeInTheDocument();
    expect(screen.getByText("Serial number: SER-1")).toBeInTheDocument();
    expect(screen.getByText("Filesystem label: BACKUP")).toBeInTheDocument();
    expect(screen.getByRole("combobox", { name: "Script group" })).toHaveTextContent("btrfs-zoned");
    expect(screen.queryByRole("textbox", { name: "Name" })).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Start archive" }));

    await waitFor(() =>
      expect(writeMedia).toHaveBeenCalledExactlyOnceWith({
        id: 20n,
        target: {
          kind: MediaKind.VOLUME,
          device: disk,
          mode: ArchiveWriteMode.APPEND,
          identity: "",
          name: "",
          compression: builtinCompression,
          scriptGroup: "btrfs-zoned",
        },
      }),
    );
  });

  it("shows the name the Volume script suggested as the placeholder of a Hard disk that is not registered", async () => {
    useHardDisk({ defaultName: "EXAMPLEDISK14T SN0A1B2C" });
    render(<WriteMediaDialog job={job} />);

    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await chooseHardDisk();
    expect(screen.getByRole("textbox", { name: "Name" })).toHaveAttribute("placeholder", "EXAMPLEDISK14T SN0A1B2C");
  });

  it("shows the new identity, not the current one, as the Name placeholder when FORMAT has no suggested name", async () => {
    useHardDisk({ signatures: [{ type: "ext4", uuid: diskIdentity, label: "BACKUP", offset: "0x438" }], defaultName: diskIdentity });
    render(<WriteMediaDialog job={job} />);

    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await chooseHardDisk();
    expect(screen.getByRole("textbox", { name: "Name" })).toHaveAttribute("placeholder", diskIdentity);
    await userEvent.click(screen.getByRole("combobox", { name: "Hard disk action" }));
    await userEvent.click(screen.getByRole("option", { name: "FORMAT" }));
    expect(screen.getByRole("textbox", { name: "Name" })).toHaveAttribute("placeholder", "The Volume's new identity");
  });

  it("names the new Library record of a Hard disk that is not registered and sends the chosen Script group", async () => {
    useHardDisk();
    render(<WriteMediaDialog job={job} />);

    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await chooseHardDisk();
    expect(screen.getByText("This Media is not registered in the Library.")).toBeInTheDocument();
    expect(screen.getByRole("textbox", { name: "Name" })).toHaveAttribute("placeholder", diskIdentity);
    await userEvent.type(screen.getByRole("textbox", { name: "Name" }), " Backup ");
    await userEvent.click(screen.getByRole("combobox", { name: "Script group" }));
    await userEvent.click(screen.getByRole("option", { name: /^ext4/ }));
    await userEvent.click(screen.getByRole("button", { name: "Start archive" }));

    await waitFor(() => expect(writeMedia).toHaveBeenCalledOnce());
    expect(writeMedia.mock.calls[0][0].target).toMatchObject({
      kind: MediaKind.VOLUME,
      device: disk,
      mode: ArchiveWriteMode.APPEND,
      name: "Backup",
      scriptGroup: "ext4",
    });
    expect(writeMedia.mock.calls[0][0].target.profile).toBeUndefined();
  });

  it("clears the typed name when another Hard disk is chosen", async () => {
    useHardDisk();
    deviceList.mockReturnValue(
      call({
        devices: [hardDisk(disk), hardDisk("/dev/disk/by-id/ata-C")],
        scriptGroups: [
          { name: "ext4", types: ["hdd"], canFormat: true },
          { name: "btrfs-zoned", types: ["hm-smr"], canFormat: false },
        ],
      }),
    );
    render(<WriteMediaDialog job={job} />);

    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await chooseHardDisk();
    await userEvent.type(screen.getByRole("textbox", { name: "Name" }), "Backup");
    await userEvent.click(screen.getByRole("combobox", { name: "Hard disk" }));
    await userEvent.click(screen.getByRole("option", { name: /ata-C/ }));
    await waitFor(() => expect(mediaInspect).toHaveBeenLastCalledWith({ kind: MediaKind.VOLUME, device: "/dev/disk/by-id/ata-C", identity: undefined }));
    expect(await screen.findByRole("textbox", { name: "Name" })).toHaveValue("");
    await waitFor(() => expect(screen.getByRole("combobox", { name: "Script group" })).toHaveTextContent("btrfs-zoned"));
    await userEvent.click(screen.getByRole("button", { name: "Start archive" }));
    await waitFor(() => expect(writeMedia).toHaveBeenCalledOnce());
    expect(writeMedia.mock.calls[0][0].target).toMatchObject({ device: "/dev/disk/by-id/ata-C", name: "" });
  });

  it("retries a failed Hard disk inspection", async () => {
    useHardDisk();
    mediaInspect.mockImplementationOnce(() => ({ response: Promise.reject(new Error("Inspection offline")) }));
    render(<WriteMediaDialog job={job} />);

    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await userEvent.click(await screen.findByRole("combobox", { name: "Hard disk" }));
    await userEvent.click(screen.getByRole("option", { name: /ata-A/ }));
    expect(await screen.findByText("Inspection offline")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Retry" }));
    await screen.findByRole("combobox", { name: "Script group" });
    expect(mediaInspect).toHaveBeenCalledTimes(2);
    expect(mediaInspect).toHaveBeenLastCalledWith({ kind: MediaKind.VOLUME, device: disk, identity: undefined });
    expect(screen.queryByText("Inspection offline")).not.toBeInTheDocument();
  });

  it("waits for a Script group when none is recommended and several are configured", async () => {
    useHardDisk({ recommended: "" });
    render(<WriteMediaDialog job={job} />);

    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await chooseHardDisk();
    expect(screen.getByText("No Script group is recommended for this type.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Start archive" })).toBeDisabled();
    await userEvent.click(screen.getByRole("combobox", { name: "Script group" }));
    await userEvent.click(screen.getByRole("option", { name: /^ext4/ }));
    expect(screen.getByRole("button", { name: "Start archive" })).toBeEnabled();
  });

  it("formats a Hard disk without a filesystem only after its device name is typed again", async () => {
    useHardDisk({ identity: "", signatures: [{ type: "gpt", uuid: "", label: "", offset: "0x200" }] });
    render(<WriteMediaDialog job={job} />);

    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await chooseHardDisk();

    // The disk can only be formatted, and the existing data it would erase is listed first.
    expect(screen.getByText("This Hard disk has no filesystem, so it can only be formatted.")).toBeInTheDocument();
    expect(screen.queryByRole("combobox", { name: "Hard disk action" })).not.toBeInTheDocument();
    expect(screen.getByText("FORMAT erases the whole Hard disk. Confirm its device name before starting.")).toBeInTheDocument();
    expect(screen.getByRole("table", { name: "Existing data on this disk" })).toHaveTextContent("gpt");
    expect(screen.getByText(/member of a storage pool, a RAID or LVM/)).toBeInTheDocument();

    // Only a Script group that can format is offered, and the exact device name starts the write.
    await userEvent.click(screen.getByRole("combobox", { name: "Script group" }));
    expect(screen.queryByRole("option", { name: /btrfs-zoned/ })).not.toBeInTheDocument();
    expect(screen.queryByRole("option", { name: /xfs-ssd/ })).not.toBeInTheDocument();
    await userEvent.keyboard("{Escape}");
    expect(screen.getByRole("combobox", { name: "Script group" })).toHaveTextContent("ext4");
    const start = screen.getByRole("button", { name: "Start archive" });
    expect(start).toBeDisabled();
    await userEvent.type(screen.getByRole("textbox", { name: /Confirm FORMAT device name/ }), "/dev/disk/by-id/ata-");
    expect(start).toBeDisabled();
    await userEvent.type(screen.getByRole("textbox", { name: /Confirm FORMAT device name/ }), "A");
    await userEvent.type(screen.getByRole("textbox", { name: "Name" }), "Photos");
    expect(start).toBeEnabled();
    await userEvent.click(start);

    await waitFor(() => expect(writeMedia).toHaveBeenCalledOnce());
    expect(writeMedia.mock.calls[0][0].target).toMatchObject({
      kind: MediaKind.VOLUME,
      device: disk,
      mode: ArchiveWriteMode.FORMAT,
      identity: "",
      name: "Photos",
      scriptGroup: "ext4",
    });
  });

  it("offers FORMAT of an unregistered Hard disk beside APPEND and none for a registered one", async () => {
    useHardDisk({ signatures: [{ type: "ext4", uuid: diskIdentity, label: "BACKUP", offset: "0x438" }] });
    const { unmount } = render(<WriteMediaDialog job={job} />);

    // APPEND is the default and FORMAT shows what it would erase.
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await chooseHardDisk();
    expect(screen.getByRole("combobox", { name: "Hard disk action" })).toHaveTextContent("APPEND");
    expect(screen.queryByRole("textbox", { name: /Confirm FORMAT device name/ })).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("combobox", { name: "Hard disk action" }));
    await userEvent.click(screen.getByRole("option", { name: "FORMAT" }));
    expect(screen.getByRole("table", { name: "Existing data on this disk" })).toHaveTextContent("ext4");
    expect(screen.getByRole("button", { name: "Start archive" })).toBeDisabled();
    unmount();

    // A disk with a Library record offers no FORMAT.
    useHardDisk({ media: Media.create({ id: 8n, kind: MediaKind.VOLUME, identity: diskIdentity, name: "Offline HDD", capacityBytes: 1024n }) });
    render(<WriteMediaDialog job={job} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await chooseHardDisk();
    expect(screen.queryByRole("combobox", { name: "Hard disk action" })).not.toBeInTheDocument();
    expect(screen.queryByText(/FORMAT erases the whole Hard disk/)).not.toBeInTheDocument();
  });

  it("says when no Hard disk is listed", async () => {
    render(<WriteMediaDialog job={job} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    expect(await screen.findByText("No Hard disk is listed. Configure a Script group to use Hard disks.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Start archive" })).toBeDisabled();
  });
});

it.each(
  [{ writeDetail: "" }, { writeDetail: "", recordBytes: undefined }, { writeDetail: "Tape device is unavailable: Tape device is in use" }].map((test) => ({
    recordBytes: 262144,
    ...test,
  })),
)("submits the device tar default with size $recordBytes only when the server allows it: '$writeDetail'", async ({ writeDetail, recordBytes }) => {
  const options = { recordMode: TapeRecordMode.VARIABLE, recordBytes };
  settingsGet.mockReturnValue(
    call({
      value: SettingsValue.create({
        value: {
          oneofKind: "device",
          device: deviceSettings({
            devices: [
              {
                device: "/dev/nst0",
                options: { oneofKind: "tape", tape: { readOrder: 0, defaultFormat: "tar_pax_v1", tarFormat: options, readParameters: [] } },
              },
            ],
          }),
        },
      }),
    }),
  );
  deviceInspect.mockImplementation(serverVerdict({ writeDetail }));
  render(<WriteMediaDialog job={job} />);
  await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
  await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
  await userEvent.click(screen.getByRole("option", { name: "Tape" }));
  const barcode = await screen.findByRole("textbox", { name: "Tape barcode" });
  await userEvent.type(barcode, "ABC123");
  await userEvent.click(screen.getByRole("button", { name: "Check Tape" }));
  await userEvent.type(screen.getByRole("textbox", { name: "Tape Name" }), "Tar Tape");
  expect(screen.getByRole("button", { name: "Start archive" })).toBeDisabled();
  await userEvent.type(screen.getByRole("textbox", { name: "Confirm FORMAT barcode" }), "ABC123");
  // The check names the exact action with the form's concrete record options.
  const concrete = { recordMode: TapeRecordMode.VARIABLE, recordBytes: recordBytes ?? 524288 };
  expect(deviceInspect).toHaveBeenLastCalledWith({
    device: "/dev/nst0",
    writeTarget: {
      kind: MediaKind.TAPE,
      device: "/dev/nst0",
      identity: "ABC123",
      name: "",
      mode: ArchiveWriteMode.FORMAT,
      profile: tarProfile(concrete),
      compression: builtinCompression,
      scriptGroup: "",
    },
  });
  if (writeDetail) {
    // The answer is information; the attempt checks the medium, so Submit stays available.
    expect(screen.getByText(writeDetail)).toBeVisible();
    expect(screen.getByRole("button", { name: "Start archive" })).toBeEnabled();
    return;
  }
  await waitFor(() => expect(screen.getByRole("button", { name: "Start archive" })).toBeEnabled());
  expect(screen.getByText(`Tar records variable · ${recordBytes ?? 524288} bytes`)).toBeInTheDocument();
  await userEvent.click(screen.getByRole("button", { name: "Start archive" }));
  await waitFor(() => expect(writeMedia).toHaveBeenCalledOnce());
  expect(writeMedia.mock.calls[0][0].target).toEqual({
    kind: MediaKind.TAPE,
    device: "/dev/nst0",
    identity: "ABC123",
    name: "Tar Tape",
    mode: ArchiveWriteMode.FORMAT,
    profile: tarProfile(concrete),
    compression: builtinCompression,
    scriptGroup: "",
  });
  expect(mediaInspect).not.toHaveBeenCalled();
});

it("submits the built-in tar values when the device saves none", async () => {
  settingsGet.mockReturnValue(deviceDefaults());
  deviceInspect.mockImplementation(serverVerdict());
  render(<WriteMediaDialog job={job} />);
  await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
  await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
  await userEvent.click(screen.getByRole("option", { name: "Tape" }));
  await userEvent.type(await screen.findByRole("textbox", { name: "Tape barcode" }), "ABC123");
  await userEvent.click(screen.getByRole("button", { name: "Check Tape" }));
  await userEvent.type(screen.getByRole("textbox", { name: "Tape Name" }), "Tar Tape");
  await userEvent.type(screen.getByRole("textbox", { name: "Confirm FORMAT barcode" }), "ABC123");
  await waitFor(() => expect(screen.getByRole("button", { name: "Start archive" })).toBeEnabled());
  await userEvent.click(screen.getByRole("button", { name: "Start archive" }));
  await waitFor(() => expect(writeMedia).toHaveBeenCalledOnce());
  expect(writeMedia.mock.calls[0][0].target.profile).toEqual(tarProfile({ recordMode: TapeRecordMode.VARIABLE, recordBytes: 524288 }));
});

it("refreshes untouched device defaults while retaining edited record values", async () => {
  deviceList.mockReturnValue(
    call({
      scriptGroups: [],
      devices: [
        { device: "drive-a", kind: 1, busy: false, detail: "" },
        { device: "drive-b", kind: 1, busy: false, detail: "" },
      ],
    }),
  );
  settingsGet.mockReturnValue(
    call({
      value: SettingsValue.create({
        value: {
          oneofKind: "device",
          device: deviceSettings({
            devices: [
              {
                device: "drive-a",
                options: {
                  oneofKind: "tape",
                  tape: {
                    readOrder: 0,
                    readParameters: [],
                    defaultFormat: "tar_pax_v1",
                    tarFormat: { recordMode: TapeRecordMode.VARIABLE, recordBytes: 262144 },
                  },
                },
              },
              {
                device: "drive-b",
                options: {
                  oneofKind: "tape",
                  tape: {
                    readOrder: 0,
                    readParameters: [],
                    defaultFormat: "tar_pax_v1",
                    tarFormat: { recordMode: TapeRecordMode.FIXED, recordBytes: 131072 },
                  },
                },
              },
            ],
          }),
        },
      }),
    }),
  );
  deviceInspect.mockReturnValue(call(InspectDeviceResponse.create()));
  render(<WriteMediaDialog job={job} />);
  await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
  await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
  await userEvent.click(screen.getByRole("option", { name: "Tape" }));
  await userEvent.click(screen.getByRole("combobox", { name: "Tape device" }));
  await userEvent.click(screen.getByRole("option", { name: "drive-a" }));
  await userEvent.click(screen.getByRole("button", { name: /Advanced/ }));
  const size = screen.getByRole("spinbutton", { name: "Record size (bytes)" });
  await userEvent.clear(size);
  await userEvent.type(size, "524288");
  await userEvent.click(screen.getByRole("combobox", { name: "Tape device" }));
  await userEvent.click(screen.getByRole("option", { name: "drive-b" }));
  expect(screen.getByRole("spinbutton", { name: "Record size (bytes)" })).toHaveValue(524288);
  expect(screen.getByRole("combobox", { name: "Record mode" })).toHaveTextContent("Fixed");
  expect(mediaInspect).not.toHaveBeenCalled();
});

it("keeps failed device defaults unknown until an explicit refresh succeeds", async () => {
  settingsGet.mockImplementationOnce(() => ({ response: Promise.reject(new Error("Device defaults unavailable")) }));
  settingsGet.mockReturnValue(
    call({
      value: SettingsValue.create({
        value: {
          oneofKind: "device",
          device: deviceSettings({
            devices: [{ device: "/dev/nst0", options: { oneofKind: "tape", tape: { readOrder: 0, defaultFormat: "tar_pax_v1", readParameters: [] } } }],
          }),
        },
      }),
    }),
  );
  deviceInspect.mockReturnValue(call(InspectDeviceResponse.create()));
  render(<WriteMediaDialog job={job} />);
  await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
  await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
  await userEvent.click(screen.getByRole("option", { name: "Tape" }));
  expect(await screen.findByText("Device defaults unavailable")).toBeVisible();
  expect(mediaInspect).not.toHaveBeenCalled();
  await userEvent.click(screen.getByRole("button", { name: "Refresh devices" }));
  await userEvent.click(screen.getByRole("combobox", { name: "Tape device" }));
  await userEvent.click(screen.getByRole("option", { name: "/dev/nst0" }));
  expect(screen.getByRole("combobox", { name: "Tape format" })).toHaveTextContent("Tar");
  expect(mediaInspect).not.toHaveBeenCalled();
});

it("requires an explicit action when LTFS cartridge inspection discovers a registered tar profile", async () => {
  const existing = Media.create({
    id: 7n,
    kind: MediaKind.TAPE,
    identity: "ABC001",
    name: "Tar Tape",
    profile: {
      kind: {
        oneofKind: "tape",
        tape: tapeProfile("tar_pax_v1"),
      },
    },
  });
  mediaInspect.mockReturnValue(call({ identity: "ABC001", media: existing, fileCount: 1n }));
  deviceInspect.mockImplementation(serverVerdict({ registered: existing }));
  mediaList.mockImplementation(({ param }: { param: { oneofKind: string; list?: { kinds: MediaKind[] } } }) =>
    call({ media: param.list?.kinds.includes(MediaKind.TAPE) ? [existing] : [] }),
  );
  render(<WriteMediaDialog job={job} />);
  await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
  await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
  await userEvent.click(screen.getByRole("option", { name: "Tape" }));
  expect(await screen.findByRole("combobox", { name: "Tape action" })).toHaveTextContent("Select Tape action");
  expect(screen.getByRole("button", { name: "Start archive" })).toBeDisabled();
  await userEvent.click(screen.getByRole("combobox", { name: "Tape action" }));
  await userEvent.click(screen.getByRole("option", { name: "APPEND" }));
  await userEvent.click(screen.getByRole("button", { name: "Check Tape" }));
  await waitFor(() => expect(screen.getByRole("button", { name: "Start archive" })).toBeEnabled());
  await userEvent.click(screen.getByRole("button", { name: "Start archive" }));
  await waitFor(() => expect(writeMedia).toHaveBeenCalledOnce());
  expect(writeMedia.mock.calls[0][0].target).toMatchObject({ kind: MediaKind.TAPE, mode: ArchiveWriteMode.APPEND });
  expect(writeMedia.mock.calls[0][0].target.profile).toBeUndefined();
});

const tarDefaults = (options = {}) => {
  settingsGet.mockReturnValue(
    call({
      value: SettingsValue.create({
        value: {
          oneofKind: "device",
          device: deviceSettings({
            devices: [
              {
                device: "/dev/nst0",
                options: { oneofKind: "tape", tape: TapeDeviceSettings.create({ defaultFormat: "tar_pax_v1", tarFormat: options }) },
              },
            ],
          }),
        },
      }),
    }),
  );
};
const openTar = async () => {
  render(<WriteMediaDialog job={job} />);
  await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
  await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
  await userEvent.click(screen.getByRole("option", { name: "Tape" }));
  await screen.findByRole("textbox", { name: "Tape barcode" });
};
const confirmTar = async () => {
  await userEvent.type(screen.getByRole("textbox", { name: "Tape barcode" }), "ABC123");
  await userEvent.click(screen.getByRole("button", { name: "Check Tape" }));
  await userEvent.type(screen.getByRole("textbox", { name: "Tape Name" }), "Archive Tape");
  await userEvent.type(screen.getByRole("textbox", { name: "Confirm FORMAT barcode" }), "ABC123");
};

it("uses script encryption without a per-FORMAT toggle or algorithm admission gate", async () => {
  tarDefaults({ recordMode: TapeRecordMode.VARIABLE });
  deviceInspect.mockImplementation(serverVerdict());
  await openTar();
  await confirmTar();
  expect(screen.getByText("A new key is generated for FORMAT.")).toBeVisible();
  expect(screen.queryByRole("combobox", { name: "Tar hardware encryption" })).not.toBeInTheDocument();
  expect(screen.queryByRole("combobox", { name: "Encryption algorithm" })).not.toBeInTheDocument();
  await userEvent.click(screen.getByRole("button", { name: "Start archive" }));
  await waitFor(() => expect(writeMedia).toHaveBeenCalledOnce());
  expect(tarOf(writeMedia.mock.calls[0][0].target)).toEqual({ recordMode: TapeRecordMode.VARIABLE, recordBytes: 524288 });
});

it.each([
  { source: "device defaults", saved: { recordMode: TapeRecordMode.FIXED, recordBytes: 131072 }, mode: TapeRecordMode.FIXED, bytes: 131072 },
  { source: "built-in values", saved: {}, mode: TapeRecordMode.VARIABLE, bytes: 524288 },
])("fills the record options from $source and checks an in-place edit again before submitting it", async ({ saved, mode, bytes }) => {
  tarDefaults(saved);
  deviceInspect.mockImplementation(serverVerdict());
  await openTar();
  await confirmTar();
  await userEvent.click(screen.getByRole("button", { name: /^Advanced/ }));
  expect(screen.getByRole("spinbutton", { name: "Record size (bytes)" })).toHaveValue(bytes);
  await userEvent.click(screen.getByRole("combobox", { name: "Record mode" }));
  expect(screen.queryByRole("option", { name: /device default/i })).not.toBeInTheDocument();
  await userEvent.click(screen.getByRole("option", { name: mode === TapeRecordMode.FIXED ? "Variable" : "Fixed" }));
  await waitFor(() => expect(deviceInspect).toHaveBeenCalledTimes(3));
  expect(tarOf(deviceInspect.mock.calls[2][0].writeTarget)?.recordMode).toBe(mode === TapeRecordMode.FIXED ? TapeRecordMode.VARIABLE : TapeRecordMode.FIXED);
  await waitFor(() => expect(screen.getByRole("button", { name: "Start archive" })).toBeEnabled());
  await userEvent.click(screen.getByRole("button", { name: "Start archive" }));
  await waitFor(() => expect(writeMedia).toHaveBeenCalledOnce());
  expect(tarOf(writeMedia.mock.calls[0][0].target)).toEqual({
    recordMode: mode === TapeRecordMode.FIXED ? TapeRecordMode.VARIABLE : TapeRecordMode.FIXED,
    recordBytes: bytes,
  });
});

it("marks an empty record size and replaces a check answer once the size is fixed", async () => {
  tarDefaults();
  deviceInspect.mockImplementation(serverVerdict());
  await openTar();
  await userEvent.click(screen.getByRole("button", { name: /^Advanced/ }));
  const size = screen.getByRole("spinbutton", { name: "Record size (bytes)" });
  await userEvent.clear(size);
  expect(size).toHaveAttribute("aria-invalid", "true");
  await confirmTar();
  expect(await screen.findByText("tar FORMAT requires record_mode and record_bytes")).toBeVisible();
  expect(screen.getByRole("button", { name: "Start archive" })).toBeDisabled();
  await userEvent.type(size, "524288");
  await waitFor(() => expect(screen.queryByText("tar FORMAT requires record_mode and record_bytes")).not.toBeInTheDocument());
  await waitFor(() => expect(screen.getByRole("button", { name: "Start archive" })).toBeEnabled());
  expect(tarOf(deviceInspect.mock.lastCall?.[0].writeTarget)).toEqual({ recordMode: TapeRecordMode.VARIABLE, recordBytes: 524288 });
});

const registeredTar = Media.create({
  id: 7n,
  kind: MediaKind.TAPE,
  identity: "ABC123",
  name: "Registered Tape",
  encryptionKeySaved: true,
  profile: {
    kind: {
      oneofKind: "tape",
      tape: tapeProfile("tar_pax_v1", { tar: { recordMode: TapeRecordMode.VARIABLE, recordBytes: 524288 } }),
    },
  },
});

it("checks a registered barcode again when APPEND switches to FORMAT and back", async () => {
  tarDefaults();
  deviceInspect.mockImplementation(serverVerdict({ registered: registeredTar }));
  mediaList.mockImplementation(({ param }: { param: { list?: { kinds: MediaKind[] } } }) =>
    call({ media: param.list?.kinds.includes(MediaKind.TAPE) ? [registeredTar] : [] }),
  );
  await openTar();
  await userEvent.click(screen.getByRole("combobox", { name: "Tape action" }));
  await userEvent.click(screen.getByRole("option", { name: "APPEND" }));
  await userEvent.type(screen.getByRole("textbox", { name: "Tape barcode" }), "ABC123");
  await userEvent.click(screen.getByRole("button", { name: "Check Tape" }));
  expect(await screen.findByText(/Encryption: On/)).toBeVisible();
  expect(screen.getByRole("button", { name: "Start archive" })).toBeEnabled();
  await userEvent.click(screen.getByRole("combobox", { name: "Tape action" }));
  await userEvent.click(screen.getByRole("option", { name: "FORMAT" }));
  await userEvent.type(screen.getByRole("textbox", { name: "Confirm FORMAT barcode" }), "ABC123");
  expect(await screen.findByText(registeredDetail)).toBeVisible();
  expect(screen.getByRole("button", { name: "Start archive" })).toBeEnabled();
  await userEvent.click(screen.getByRole("combobox", { name: "Tape action" }));
  await userEvent.click(screen.getByRole("option", { name: "APPEND" }));
  await waitFor(() => expect(screen.getByRole("button", { name: "Start archive" })).toBeEnabled());
  expect(deviceInspect).toHaveBeenCalledTimes(4);
});

it("rejects a late registration result after the barcode changes", async () => {
  tarDefaults();
  deviceInspect.mockImplementation(serverVerdict({ registered: registeredTar }));
  let finish!: (value: { media: Media[] }) => void;
  mediaList.mockImplementation(({ param }: { param: { list?: { kinds: MediaKind[]; query: string } } }) =>
    param.list?.kinds.includes(MediaKind.TAPE) && param.list.query === "ABC123"
      ? {
          response: new Promise((resolve) => {
            finish = resolve;
          }),
        }
      : call({ media: [] }),
  );
  await openTar();
  const barcode = screen.getByRole("textbox", { name: "Tape barcode" });
  await userEvent.type(barcode, "ABC123");
  await userEvent.click(screen.getByRole("button", { name: "Check Tape" }));
  await userEvent.clear(barcode);
  await userEvent.type(barcode, "XYZ789");
  await userEvent.click(screen.getByRole("button", { name: "Check Tape" }));
  await userEvent.type(screen.getByRole("textbox", { name: "Tape Name" }), "New Tape");
  await userEvent.type(screen.getByRole("textbox", { name: "Confirm FORMAT barcode" }), "XYZ789");
  await act(async () => finish({ media: [registeredTar] }));
  expect(barcode).toHaveValue("XYZ789");
  expect(screen.queryByText(registeredDetail)).not.toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Start archive" })).toBeEnabled();
});

it("checks a pending APPEND barcode again after switching to FORMAT", async () => {
  tarDefaults();
  deviceInspect.mockImplementation(serverVerdict({ registered: registeredTar }));
  let finish!: (value: { media: Media[] }) => void;
  mediaList.mockImplementation(({ param }: { param: { list?: { kinds: MediaKind[] } } }) =>
    param.list?.kinds.includes(MediaKind.TAPE)
      ? {
          response: new Promise((resolve) => {
            finish = resolve;
          }),
        }
      : call({ media: [] }),
  );
  await openTar();
  await userEvent.click(screen.getByRole("combobox", { name: "Tape action" }));
  await userEvent.click(screen.getByRole("option", { name: "APPEND" }));
  await userEvent.type(screen.getByRole("textbox", { name: "Tape barcode" }), "ABC123");
  await userEvent.click(screen.getByRole("button", { name: "Check Tape" }));
  await userEvent.click(screen.getByRole("combobox", { name: "Tape action" }));
  await userEvent.click(screen.getByRole("option", { name: "FORMAT" }));
  await userEvent.type(screen.getByRole("textbox", { name: "Tape Name" }), "Requested FORMAT");
  await userEvent.type(screen.getByRole("textbox", { name: "Confirm FORMAT barcode" }), "ABC123");
  await act(async () => finish({ media: [registeredTar] }));
  expect(screen.getByRole("combobox", { name: "Tape action" })).toHaveTextContent("FORMAT");
  expect(screen.getByRole("textbox", { name: "Tape Name" })).toHaveValue("Requested FORMAT");
  expect(screen.getByText(registeredDetail)).toBeVisible();
  expect(screen.getByRole("button", { name: "Start archive" })).toBeEnabled();
});

it("keeps Start archive available while a tar write check is pending", async () => {
  tarDefaults();
  deviceInspect.mockImplementation((request: InspectDeviceRequest) => (request.writeTarget ? { response: new Promise(() => {}) } : serverVerdict()(request)));
  await openTar();
  await userEvent.type(screen.getByRole("textbox", { name: "Tape barcode" }), "ABC123");
  await userEvent.click(screen.getByRole("button", { name: "Check Tape" }));
  await userEvent.type(screen.getByRole("textbox", { name: "Confirm FORMAT barcode" }), "ABC123");
  expect(screen.getByRole("button", { name: "Start archive" })).toBeEnabled();
});

it("uses Tar for a drive without a saved default format", async () => {
  // An unset default resolves to Tar and inspects the drive passively instead of the LTFS cartridge.
  settingsGet.mockReturnValue(deviceDefaults());
  deviceInspect.mockImplementation(serverVerdict());
  render(<WriteMediaDialog job={job} />);
  await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
  await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
  await userEvent.click(screen.getByRole("option", { name: "Tape" }));
  await waitFor(() => expect(deviceInspect).toHaveBeenCalledWith({ device: "/dev/nst0", writeTarget: undefined }));
  expect(screen.getByRole("combobox", { name: "Tape format" })).toHaveTextContent("Tar");
  expect(screen.getByRole("combobox", { name: "Tape action" })).toHaveTextContent("FORMAT");
  expect(mediaInspect).not.toHaveBeenCalled();
});

it.each([
  { name: "pre-LTO-5 densities", codes: [0x44, 0x46], ltfs: false },
  { name: "an LTO-5 density", codes: [0x46, 0x58], ltfs: true },
  { name: "unknown densities", codes: [], ltfs: true },
])("offers LTFS for a drive reporting $name only when it can write it", async ({ codes, ltfs }) => {
  settingsGet.mockReturnValue(deviceDefaults());
  deviceInspect.mockReturnValue(call(InspectDeviceResponse.create({ report: { oneofKind: "tape", tape: { supportedDensityCodes: codes, features: [] } } })));
  render(<WriteMediaDialog job={job} />);
  await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
  await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
  await userEvent.click(screen.getByRole("option", { name: "Tape" }));
  await waitFor(() => expect(deviceInspect).toHaveBeenCalled());
  await userEvent.click(screen.getByRole("combobox", { name: "Tape format" }));
  expect(screen.getAllByRole("option").map((option) => option.textContent)).toEqual(ltfs ? ["LTFS", "Tar"] : ["Tar"]);
  if (ltfs) expect(screen.queryByText("This drive does not support LTFS (needs LTO-5 or later).")).not.toBeInTheDocument();
  else expect(screen.getByText("This drive does not support LTFS (needs LTO-5 or later).")).toBeVisible();
});

describe("WriteMediaDialog Disc", () => {
  it("shows the drive's read-back setting and sends it or the change made for this burn", async () => {
    deviceList.mockReturnValue(
      call({
        scriptGroups: [],
        devices: [
          { device: "/dev/nst0", busy: false, detail: "", kind: DeviceKind.TAPE },
          { device: "/dev/sr0", busy: false, detail: "", kind: DeviceKind.DISC },
        ],
      }),
    );
    settingsGet.mockReturnValue(
      call({
        value: SettingsValue.create({
          value: {
            oneofKind: "device",
            device: deviceSettings({ devices: [{ device: "/dev/sr0", options: { oneofKind: "disc", disc: { readBack: false } } }] }),
          },
        }),
      }),
    );
    render(<WriteMediaDialog job={job} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
    await userEvent.click(await screen.findByRole("option", { name: "Disc" }));

    // The sole Disc device is chosen and its saved setting turns read-back off.
    const readBack = await screen.findByRole("checkbox", { name: "Read back after burning" });
    await waitFor(() => expect(readBack).not.toBeChecked());
    await userEvent.type(screen.getByRole("textbox", { name: "Disc name" }), " Photos ");
    await userEvent.click(screen.getByRole("button", { name: "Start archive" }));
    await waitFor(() => expect(writeMedia).toHaveBeenCalledTimes(1));
    // Unchanged, the burn carries the device's setting.
    expect(writeMedia.mock.calls[0][0].target).toEqual({
      kind: MediaKind.DISC,
      device: "/dev/sr0",
      mode: ArchiveWriteMode.FORMAT,
      identity: "",
      name: "Photos",
      readBack: false,
      compression: builtinCompression,
      scriptGroup: "",
    });

    // Checking the box turns read-back on for this burn.
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
    await userEvent.click(await screen.findByRole("option", { name: "Disc" }));
    await userEvent.click(await screen.findByRole("checkbox", { name: "Read back after burning" }));
    // An empty name leaves the server to name the Disc after its filesystem UUID.
    await userEvent.click(screen.getByRole("button", { name: "Start archive" }));
    await waitFor(() => expect(writeMedia).toHaveBeenCalledTimes(2));
    expect(writeMedia.mock.calls[1][0].target.name).toBe("");
    expect(writeMedia.mock.calls[1][0].target.readBack).toBe(true);
  });

  it("sends the Disc's compression, off by default and as edited for this burn", async () => {
    deviceList.mockReturnValue(call({ scriptGroups: [], devices: [{ device: "/dev/sr0", busy: false, detail: "", kind: DeviceKind.DISC }] }));
    settingsGet.mockReturnValue(call({ value: SettingsValue.create({ value: { oneofKind: "device", device: deviceSettings() } }) }));
    render(<WriteMediaDialog job={job} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
    await userEvent.click(await screen.findByRole("option", { name: "Disc" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Start archive" })).toBeEnabled());
    await userEvent.click(await screen.findByRole("button", { name: /^Compression/ }));
    await userEvent.click(screen.getByRole("checkbox", { name: /Compress/ }));
    const workers = screen.getByRole("spinbutton", { name: "Workers" });
    await userEvent.clear(workers);
    await userEvent.type(workers, "7");
    const frameSize = screen.getByRole("spinbutton", { name: "Frame size (MiB)" });
    expect(frameSize).toHaveValue(16);
    await userEvent.clear(frameSize);
    await userEvent.type(frameSize, "32");
    await userEvent.click(screen.getByRole("button", { name: "Start archive" }));
    await waitFor(() => expect(writeMedia).toHaveBeenCalledOnce());
    expect(writeMedia.mock.calls[0][0].target.compression).toEqual({
      enabled: true,
      algorithm: "zstd",
      level: CompressionLevel.DEFAULT,
      workers: 7,
      frameSizeMib: 32,
    });
  });

  it("blocks a Disc burn while the Device settings are unknown", async () => {
    deviceList.mockReturnValue(call({ scriptGroups: [], devices: [{ device: "/dev/sr0", busy: false, detail: "", kind: DeviceKind.DISC }] }));
    settingsGet.mockImplementationOnce(() => ({ response: Promise.reject(new Error("Device defaults unavailable")) }));
    render(<WriteMediaDialog job={job} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
    await userEvent.click(await screen.findByRole("option", { name: "Disc" }));
    expect(await screen.findByText("Device defaults are unavailable. Refresh devices to try again.")).toBeVisible();
    expect(screen.getByRole("button", { name: "Start archive" })).toBeDisabled();
  });
});

describe("WriteMediaDialog Compression", () => {
  const tapeSettings = (device: string, compression?: CompressionOptions) => ({
    device,
    options: { oneofKind: "tape" as const, tape: TapeDeviceSettings.create({ defaultFormat: "ltfs_v1", compression }) },
  });
  const useSettings = (...devices: ReturnType<typeof tapeSettings>[]) =>
    settingsGet.mockReturnValue(call({ value: SettingsValue.create({ value: { oneofKind: "device", device: deviceSettings({ devices }) } }) }));
  const chooseTape = async () => {
    render(<WriteMediaDialog job={job} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
    await userEvent.click(screen.getByRole("option", { name: "Tape" }));
  };
  const formatLTFS = async () => {
    await userEvent.type(await screen.findByRole("textbox", { name: "Tape Name" }), "New Tape");
    await userEvent.type(screen.getByRole("textbox", { name: "Confirm FORMAT barcode" }), "ABC001");
  };
  const sentCompression = () => writeMedia.mock.calls[0][0].target.compression;

  it("copies the device's saved compression over the built-in values into the target", async () => {
    useSettings(tapeSettings("/dev/nst0", { enabled: true, level: CompressionLevel.BEST }));
    mediaInspect.mockReturnValue(call({ identity: "ABC001", fileCount: 0n }));
    await chooseTape();
    await formatLTFS();
    expect(await screen.findByRole("button", { name: "Compression On · Zstandard · Best · 4 workers" })).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Start archive" }));
    await waitFor(() => expect(writeMedia).toHaveBeenCalledOnce());
    expect(sentCompression()).toEqual({ enabled: true, algorithm: "zstd", level: CompressionLevel.BEST, workers: 4, frameSizeMib: 16 });
  });

  it("keeps an edit when another device is selected and fills the other fields from that device", async () => {
    deviceList.mockReturnValue(
      call({
        scriptGroups: [],
        devices: [
          { device: "drive-a", kind: 1, busy: false, detail: "" },
          { device: "drive-b", kind: 1, busy: false, detail: "" },
        ],
      }),
    );
    useSettings(tapeSettings("drive-a", { enabled: true, algorithm: "lz4", workers: 2 }), tapeSettings("drive-b", { level: CompressionLevel.FASTEST }));
    mediaInspect.mockReturnValue(call({ identity: "ABC001", fileCount: 0n }));
    await chooseTape();
    await userEvent.click(screen.getByRole("combobox", { name: "Tape device" }));
    await userEvent.click(screen.getByRole("option", { name: "drive-a" }));
    await userEvent.click(await screen.findByRole("button", { name: /^Compression/ }));
    expect(screen.getByRole("spinbutton", { name: "Workers" })).toHaveValue(2);
    expect(screen.getByRole("combobox", { name: "Algorithm" })).toHaveTextContent("LZ4");
    const workers = screen.getByRole("spinbutton", { name: "Workers" });
    await userEvent.clear(workers);
    await userEvent.type(workers, "8");
    await userEvent.click(screen.getByRole("combobox", { name: "Tape device" }));
    await userEvent.click(screen.getByRole("option", { name: "drive-b" }));
    await formatLTFS();
    await userEvent.click(screen.getByRole("button", { name: "Start archive" }));
    await waitFor(() => expect(writeMedia).toHaveBeenCalledOnce());
    expect(sentCompression()).toEqual({ enabled: false, algorithm: "zstd", level: CompressionLevel.FASTEST, workers: 8, frameSizeMib: 16 });
  });

  it.each([
    { field: "Workers", above: "257", message: "Workers must be a whole number between 1 and 256." },
    { field: "Frame size (MiB)", above: "129", message: "Frame size must be a whole number of MiB between 1 and 128." },
  ])("blocks the write while the $field value is invalid", async ({ field, above, message }) => {
    useSettings(tapeSettings("/dev/nst0"));
    mediaInspect.mockReturnValue(call({ identity: "ABC001", fileCount: 0n }));
    await chooseTape();
    await formatLTFS();
    await waitFor(() => expect(screen.getByRole("button", { name: "Start archive" })).toBeEnabled());
    await userEvent.click(screen.getByRole("button", { name: /^Compression/ }));
    const input = screen.getByRole("spinbutton", { name: field });
    await userEvent.clear(input);
    expect(input).toHaveAttribute("aria-invalid", "true");
    expect(screen.getByRole("button", { name: "Start archive" })).toBeDisabled();
    await userEvent.type(input, above);
    expect(screen.getByText(message)).toBeVisible();
    expect(screen.getByRole("button", { name: "Start archive" })).toBeDisabled();
  });

  it("blocks a Volume write while the defaults are unknown", async () => {
    useHardDisk();
    settingsGet.mockImplementationOnce(() => ({ response: Promise.reject(new Error("Settings offline")) }));
    render(<WriteMediaDialog job={job} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await userEvent.click(await screen.findByRole("combobox", { name: "Hard disk" }));
    await userEvent.click(screen.getByRole("option", { name: /ata-A/ }));
    expect(await screen.findByText("Device defaults are unavailable. Refresh devices to try again.")).toBeVisible();
    expect(screen.getByRole("button", { name: "Start archive" })).toBeDisabled();
    expect(writeMedia).not.toHaveBeenCalled();
  });

  it("submits the Volume built-in values off, and the values the user changed", async () => {
    useHardDisk();
    render(<WriteMediaDialog job={job} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await chooseHardDisk();
    await userEvent.click(screen.getByRole("button", { name: /^Compression/ }));
    await userEvent.click(screen.getByRole("checkbox", { name: "Compress files" }));
    await userEvent.click(screen.getByRole("combobox", { name: "Algorithm" }));
    await userEvent.click(screen.getByRole("option", { name: "LZ4" }));
    await userEvent.click(screen.getByRole("combobox", { name: "Level" }));
    await userEvent.click(screen.getByRole("option", { name: "Better" }));
    const workers = screen.getByRole("spinbutton", { name: "Workers" });
    await userEvent.clear(workers);
    await userEvent.type(workers, "8");
    await userEvent.click(screen.getByRole("button", { name: "Start archive" }));
    await waitFor(() => expect(writeMedia).toHaveBeenCalledOnce());
    expect(sentCompression()).toEqual({ enabled: true, algorithm: "lz4", level: CompressionLevel.BETTER, workers: 8, frameSizeMib: 16 });
  });
});
