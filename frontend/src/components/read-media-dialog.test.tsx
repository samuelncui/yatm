import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { DeviceKind, DeviceState, Media, InspectMediaResponse, MediaKind, InspectDeviceResponse } from "@/entity";

const { mediaList, deviceList, mediaInspect, deviceInspect } = vi.hoisted(() => ({
  mediaList: vi.fn(),
  deviceList: vi.fn(),
  mediaInspect: vi.fn(),
  deviceInspect: vi.fn(),
}));
vi.mock("@/api", async (importOriginal) => ({
  volumeSpaceLabel: (await importOriginal<typeof import("@/api")>()).volumeSpaceLabel,
  mediaCli: { list: mediaList, listDevices: deviceList, inspect: mediaInspect, inspectDevice: deviceInspect },
}));
import { ReadMediaDialog } from "./read-media-dialog";
import { RefreshContext } from "./job-list-state";
import { tapeProfile } from "@/test/media-profile";

const tape = Media.create({
  id: 4n,
  name: "Quarterly Tape",
  identity: "DEMO001L9",
  kind: MediaKind.TAPE,
  profile: { kind: { oneofKind: "tape", tape: tapeProfile("ltfs_v1") } },
});
const volume = Media.create({ id: 1n, name: "Review HDD", identity: "volume-uuid", kind: MediaKind.VOLUME });
const hardDisk = (device: string, state = DeviceState.USABLE, detail = "") => ({
  device,
  busy: false,
  detail,
  kind: DeviceKind.VOLUME,
  state,
  capacityBytes: 1n << 30n,
});
const scriptGroups = [
  { name: "ext4", types: ["hdd"], canFormat: true },
  { name: "btrfs-zoned", types: ["hm-smr"], canFormat: false },
];
const call = (value: unknown) => ({ response: Promise.resolve(value) });
/** The Hard disks a Volume Restore offers, and the inspection that finds the required Volume on the usable one. */
const chooseHardDisk = () => {
  deviceList.mockReturnValue(
    call({ devices: [hardDisk("/dev/disk/by-id/ata-A"), hardDisk("/dev/disk/by-id/ata-B", DeviceState.MOUNTED_ELSEWHERE, "mounted at /mnt/b")], scriptGroups }),
  );
  mediaInspect.mockReturnValue(call(InspectMediaResponse.create({ media: volume, identity: volume.identity, recommendedScriptGroup: "btrfs-zoned" })));
};
beforeEach(() => {
  vi.resetAllMocks();
  deviceInspect.mockReturnValue(call(InspectDeviceResponse.create()));
  mediaList.mockReturnValue(call({ media: [tape] }));
  deviceList.mockReturnValue(call({ devices: [{ device: "demo-drive", busy: false, detail: "", kind: 1 }], scriptGroups: [] }));
  mediaInspect.mockReturnValue(call(InspectMediaResponse.create({ media: tape, identity: tape.identity })));
});

const disc = Media.create({ id: 7n, name: "Family photos", identity: "disc-7", kind: MediaKind.DISC });
const discDevice = (device: string, busy = false) => ({ device, busy, detail: busy ? "Restore owns the device" : "", kind: DeviceKind.DISC });

describe("Disc reads", () => {
  it("offers only Disc devices for a Restore, with no Media choice, and submits the Disc target", async () => {
    mediaList.mockReturnValue(call({ media: [disc] }));
    deviceList.mockReturnValue(
      call({
        devices: [
          { device: "tape-drive", busy: false, detail: "", kind: DeviceKind.TAPE },
          discDevice("disc-a"),
          discDevice("disc-b"),
          discDevice("disc-busy", true),
        ],
      }),
    );
    const onRead = vi.fn().mockResolvedValue(undefined);
    render(<ReadMediaDialog mediaIDs={[7n]} onRead={onRead} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage to read" }));
    expect(await screen.findByText("Disc: Family photos", { selector: "strong" })).toBeInTheDocument();
    expect(screen.getByText("disc-7", { exact: false })).toBeInTheDocument();
    expect(screen.queryByRole("combobox", { name: "Storage type" })).not.toBeInTheDocument();
    expect(screen.queryByRole("combobox", { name: "Tape device" })).not.toBeInTheDocument();
    expect(screen.queryByRole("combobox", { name: "Tape Media" })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Start restore" })).toBeDisabled();
    await userEvent.click(screen.getByRole("combobox", { name: "Disc device" }));
    expect(screen.queryByRole("option", { name: "tape-drive" })).not.toBeInTheDocument();
    expect(screen.getByRole("option", { name: /disc-busy/ })).toHaveAttribute("aria-disabled", "true");
    await userEvent.click(screen.getByRole("option", { name: "disc-b" }));
    await userEvent.click(screen.getByRole("button", { name: "Start restore" }));
    expect(onRead).toHaveBeenCalledOnce();
    const target = onRead.mock.calls[0][0];
    expect(target).toMatchObject({ kind: MediaKind.DISC, device: "disc-b", scriptGroup: "", expectedMediaId: 0n });
    expect(mediaInspect).not.toHaveBeenCalled();
    expect(deviceInspect).not.toHaveBeenCalled();
  });

  it("selects the sole available Disc device for a Restore", async () => {
    mediaList.mockReturnValue(call({ media: [disc] }));
    deviceList.mockReturnValue(
      call({ devices: [{ device: "tape-drive", busy: false, detail: "", kind: DeviceKind.TAPE }, discDevice("disc-a"), discDevice("disc-busy", true)] }),
    );
    const onRead = vi.fn().mockResolvedValue(undefined);
    render(<ReadMediaDialog mediaIDs={[7n]} onRead={onRead} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage to read" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Start restore" })).toBeEnabled());
    expect(screen.getByRole("combobox", { name: "Disc device" })).toHaveTextContent("disc-a");
    await userEvent.click(screen.getByRole("button", { name: "Start restore" }));
    expect(onRead.mock.calls[0][0]).toMatchObject({ kind: MediaKind.DISC, device: "disc-a" });
  });

  it("keeps a Disc and a Tape device list apart when a Restore needs both", async () => {
    mediaList.mockReturnValue(call({ media: [disc, tape] }));
    deviceList.mockReturnValue(call({ devices: [{ device: "tape-drive", busy: false, detail: "", kind: DeviceKind.TAPE }, discDevice("disc-a")] }));
    const onRead = vi.fn().mockResolvedValue(undefined);
    render(<ReadMediaDialog mediaIDs={[7n, 4n]} onRead={onRead} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage to read" }));
    await waitFor(() => expect(screen.getByRole("combobox", { name: "Tape device" })).toHaveTextContent("tape-drive"));
    await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
    await userEvent.click(screen.getByRole("option", { name: "Disc" }));
    expect(screen.getByRole("combobox", { name: "Disc device" })).toHaveTextContent("disc-a");
    await userEvent.click(screen.getByRole("button", { name: "Start restore" }));
    expect(onRead.mock.calls[0][0]).toMatchObject({ kind: MediaKind.DISC, device: "disc-a" });
  });
});

describe("Job-bound Media selection", () => {
  it("recovers a failed device list without inspecting a replacement drive on refresh", async () => {
    deviceList.mockImplementationOnce(() => ({ response: Promise.reject(new Error("Device list offline")) }));
    render(<ReadMediaDialog mediaIDs={[4n]} onRead={vi.fn()} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage to read" }));
    expect(await screen.findByText("Device list offline")).toBeInTheDocument();
    expect(screen.queryByText("No Tape drive is configured.")).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Refresh devices" }));
    await waitFor(() => expect(screen.queryByText("Device list offline")).not.toBeInTheDocument());
    expect(mediaInspect).not.toHaveBeenCalled();
    expect(screen.getByRole("button", { name: "Start restore" })).toBeDisabled();
    await userEvent.click(screen.getByRole("combobox", { name: "Tape device" }));
    await userEvent.click(screen.getByRole("option", { name: "demo-drive" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Start restore" })).toBeEnabled());
  });

  it("ignores a device refresh from a closed dialog after reopening", async () => {
    let finish!: (value: unknown) => void;
    render(<ReadMediaDialog mediaIDs={[4n]} onRead={vi.fn()} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage to read" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Start restore" })).toBeEnabled());
    deviceList.mockReturnValueOnce({ response: new Promise((resolve) => (finish = resolve)) });
    await userEvent.click(screen.getByRole("button", { name: "Refresh devices" }));
    await userEvent.click(screen.getByRole("button", { name: "Cancel" }));
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage to read" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Start restore" })).toBeEnabled());
    await act(async () => finish({ devices: [] }));
    expect(screen.getByRole("combobox", { name: "Tape device" })).toHaveTextContent("demo-drive");
    expect(screen.getByRole("button", { name: "Start restore" })).toBeEnabled();
  });

  it.each(["ltfs_v1", "tar_pax_v1"])("settles a device refresh for a Restore of a %s Tape", async (format) => {
    const media = Media.create({ ...tape, profile: { kind: { oneofKind: "tape", tape: tapeProfile(format as "ltfs_v1" | "tar_pax_v1") } } });
    mediaList.mockReturnValue(call({ media: [media] }));
    const onRead = vi.fn().mockResolvedValue(undefined);
    render(<ReadMediaDialog mediaIDs={[4n]} onRead={onRead} />);
    const choose = "Choose archive storage to read";
    const start = "Start restore";
    await userEvent.click(screen.getByRole("button", { name: choose }));
    await waitFor(() => expect(screen.getByRole("button", { name: start })).toBeEnabled());

    let finish!: (value: unknown) => void;
    deviceList.mockReturnValueOnce({ response: new Promise((resolve) => (finish = resolve)) });
    await userEvent.click(screen.getByRole("button", { name: "Refresh devices" }));
    await act(async () => finish({ devices: [{ device: "demo-drive", busy: false, detail: "", kind: 1 }] }));

    expect(screen.queryByText("Loading devices…")).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Refresh devices" })).toBeEnabled();
    expect(screen.getByRole("combobox", { name: "Tape device" })).not.toHaveAttribute("aria-disabled", "true");
    await userEvent.click(screen.getByRole("button", { name: start }));
    expect(onRead).toHaveBeenCalledWith(expect.objectContaining({ kind: MediaKind.TAPE, device: "demo-drive" }));
  });

  it("selects the sole nonbusy drive and clears eligibility when refresh reports it busy", async () => {
    deviceList.mockReturnValueOnce(
      call({
        devices: [
          { device: "busy-drive", busy: true, detail: "Archive owns the device", kind: 1 },
          { device: "demo-drive", busy: false, detail: "", kind: 1 },
        ],
      }),
    );
    deviceList.mockReturnValue(call({ devices: [{ device: "demo-drive", busy: true, detail: "Restore owns the device", kind: 1 }] }));
    render(<ReadMediaDialog mediaIDs={[4n]} onRead={vi.fn()} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage to read" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Start restore" })).toBeEnabled());
    expect(mediaInspect).toHaveBeenCalledWith({ kind: MediaKind.TAPE, device: "demo-drive", identity: undefined });
    await userEvent.click(screen.getByRole("button", { name: "Refresh devices" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Start restore" })).toBeDisabled());
    expect(mediaInspect).toHaveBeenCalledOnce();
  });

  it("closes after starting Restore even when the Job list cannot refresh", async () => {
    mediaList.mockReturnValue(call({ media: [volume] }));
    chooseHardDisk();
    const onRead = vi.fn().mockResolvedValue(undefined);
    const refresh = vi.fn().mockRejectedValue(new Error("Catalog offline"));
    render(
      <RefreshContext.Provider value={refresh}>
        <ReadMediaDialog mediaIDs={[1n]} onRead={onRead} />
      </RefreshContext.Provider>,
    );
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage to read" }));
    await screen.findByText("Volume: Review HDD");
    await userEvent.click(screen.getByRole("combobox", { name: "Hard disk" }));
    await userEvent.click(await screen.findByRole("option", { name: /ata-A/ }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Start restore" })).toBeEnabled());
    await userEvent.click(screen.getByRole("button", { name: "Start restore" }));

    await waitFor(() => expect(refresh).toHaveBeenCalledOnce());
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(onRead).toHaveBeenCalledOnce();
  });

  it("opens a Tape Restore directly on its required Tape and submits its inspected identity", async () => {
    const onRead = vi.fn().mockResolvedValue(undefined);
    render(<ReadMediaDialog mediaIDs={[4n]} onRead={onRead} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage to read" }));
    expect(await screen.findByText("Tape: Quarterly Tape", { selector: "strong" })).toBeInTheDocument();
    expect(screen.queryByRole("combobox", { name: "Storage type" })).not.toBeInTheDocument();
    expect(screen.queryByRole("combobox", { name: "Volume" })).not.toBeInTheDocument();
    await waitFor(() => expect(screen.getByRole("button", { name: "Start restore" })).toBeEnabled());
    await userEvent.click(screen.getByRole("button", { name: "Start restore" }));
    expect(onRead).toHaveBeenCalledWith(expect.objectContaining({ kind: MediaKind.TAPE, device: "demo-drive", expectedMediaId: 0n, expectedIdentity: "" }));
  });

  it.each(["ltfs_v1", "tar_pax_v1"])("identifies a %s Tape with the same Media inspection and submits only its device", async (format) => {
    const loaded = Media.create({
      ...tape,
      profile: { kind: { oneofKind: "tape", tape: tapeProfile(format as "ltfs_v1" | "tar_pax_v1", { encryptionKey: "key" }) } },
    });
    mediaList.mockReturnValue(call({ media: [loaded] }));
    mediaInspect.mockReturnValue(call(InspectMediaResponse.create({ media: loaded, identity: loaded.identity })));
    const onRead = vi.fn().mockResolvedValue(undefined);
    render(<ReadMediaDialog mediaIDs={[4n]} onRead={onRead} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage to read" }));
    const start = screen.getByRole("button", { name: "Start restore" });
    await waitFor(() => expect(start).toBeEnabled());
    expect(mediaInspect).toHaveBeenCalledOnce();
    // Only a tar read also shows the drive's details.
    expect(deviceInspect).toHaveBeenCalledTimes(format === "tar_pax_v1" ? 1 : 0);
    expect(screen.queryByRole("combobox", { name: "Tape Media" })).not.toBeInTheDocument();
    await userEvent.click(start);
    expect(onRead).toHaveBeenCalledWith(expect.objectContaining({ kind: MediaKind.TAPE, device: "demo-drive", expectedMediaId: 0n }));
  });

  it("asks for the drive's details only after the cartridge inspection settles", async () => {
    // Both inspections hold the drive without waiting, so overlapping them would make one report busy.
    const tar = Media.create({ ...tape, profile: { kind: { oneofKind: "tape", tape: tapeProfile("tar_pax_v1") } } });
    mediaList.mockReturnValue(call({ media: [tar] }));
    let finish!: (value: unknown) => void;
    mediaInspect.mockReturnValue({ response: new Promise((resolve) => (finish = resolve)) });
    render(<ReadMediaDialog mediaIDs={[4n]} onRead={vi.fn()} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage to read" }));
    await waitFor(() => expect(mediaInspect).toHaveBeenCalledOnce());
    expect(deviceInspect).not.toHaveBeenCalled();
    await act(async () => finish(InspectMediaResponse.create({ media: tar, identity: tar.identity })));
    await waitFor(() => expect(deviceInspect).toHaveBeenCalledOnce());
    await waitFor(() => expect(screen.getByRole("button", { name: "Start restore" })).toBeEnabled());
  });

  it("restores a Volume from the chosen Hard disk with the recommended Script group", async () => {
    mediaList.mockReturnValue(call({ media: [volume] }));
    chooseHardDisk();
    const onRead = vi.fn().mockResolvedValue(undefined);
    render(<ReadMediaDialog mediaIDs={[1n]} onRead={onRead} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage to read" }));
    expect(await screen.findByText("Volume: Review HDD")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Start restore" })).toBeDisabled();
    await userEvent.click(await screen.findByRole("combobox", { name: "Hard disk" }));
    expect(screen.getByRole("option", { name: /ata-B.*mounted at \/mnt\/b/ })).toHaveAttribute("aria-disabled", "true");
    await userEvent.click(screen.getByRole("option", { name: /ata-A/ }));
    expect(mediaInspect).toHaveBeenCalledWith({ kind: MediaKind.VOLUME, device: "/dev/disk/by-id/ata-A", identity: undefined });
    await waitFor(() => expect(screen.getByRole("combobox", { name: "Script group" })).toHaveTextContent("btrfs-zoned"));
    expect(deviceInspect).not.toHaveBeenCalled();
    await userEvent.click(screen.getByRole("button", { name: "Start restore" }));
    expect(onRead).toHaveBeenCalledWith(
      expect.objectContaining({
        kind: MediaKind.VOLUME,
        device: "/dev/disk/by-id/ata-A",
        scriptGroup: "btrfs-zoned",
        expectedMediaId: 0n,
        expectedIdentity: "",
      }),
    );
  });

  it("retries a failed Hard disk inspection", async () => {
    mediaList.mockReturnValue(call({ media: [volume] }));
    chooseHardDisk();
    mediaInspect.mockImplementationOnce(() => ({ response: Promise.reject(new Error("Inspection offline")) }));
    render(<ReadMediaDialog mediaIDs={[1n]} onRead={vi.fn()} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage to read" }));
    await userEvent.click(await screen.findByRole("combobox", { name: "Hard disk" }));
    await userEvent.click(await screen.findByRole("option", { name: /ata-A/ }));
    expect(await screen.findByText("Inspection offline")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Start restore" })).toBeDisabled();
    await userEvent.click(screen.getByRole("button", { name: "Retry" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Start restore" })).toBeEnabled());
    expect(mediaInspect).toHaveBeenCalledTimes(2);
  });

  it("shows that a Hard disk does not hold the required Volume without blocking the start", async () => {
    mediaList.mockReturnValue(call({ media: [volume] }));
    chooseHardDisk();
    mediaInspect.mockReturnValue(call(InspectMediaResponse.create({ identity: "another-uuid", recommendedScriptGroup: "ext4" })));
    render(<ReadMediaDialog mediaIDs={[1n]} onRead={vi.fn()} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage to read" }));
    await userEvent.click(await screen.findByRole("combobox", { name: "Hard disk" }));
    await userEvent.click(await screen.findByRole("option", { name: /ata-A/ }));
    expect(await screen.findByText("The connected Hard disk does not hold this Job’s required Media.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Start restore" })).toBeEnabled();
  });

  it("keeps a known empty candidate list distinct from loading", async () => {
    render(<ReadMediaDialog mediaIDs={[]} onRead={vi.fn()} />);
    const chooser = screen.getByRole("button", { name: "Choose archive storage to read" });
    expect(chooser).toBeEnabled();
    await userEvent.click(chooser);
    expect(await screen.findByText("This Job has no pending Media.")).toBeVisible();
    expect(mediaList).not.toHaveBeenCalled();
    expect(screen.getByRole("button", { name: "Start restore" })).toBeDisabled();
  });

  it("does not offer unrelated storage when required Media is missing", async () => {
    mediaList.mockReturnValue(call({ media: [volume] }));
    render(<ReadMediaDialog mediaIDs={[4n]} onRead={vi.fn()} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage to read" }));
    expect(await screen.findByText("Required Media is missing from the Library.")).toBeInTheDocument();
    expect(screen.queryByRole("combobox")).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Start restore" })).toBeDisabled();
  });

  it("shows an inserted Tape whose identity differs without blocking the start", async () => {
    mediaInspect.mockReturnValue(call(InspectMediaResponse.create({ media: tape, identity: "ANOTHERL9" })));
    render(<ReadMediaDialog mediaIDs={[4n]} onRead={vi.fn()} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage to read" }));
    expect(await screen.findByText("The inserted Tape does not match this Job’s required Media.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Start restore" })).toBeEnabled();
  });

  it("keeps the start available while the Tape inspection is pending or failed", async () => {
    mediaInspect.mockReturnValueOnce({ response: new Promise(() => {}) });
    render(<ReadMediaDialog mediaIDs={[4n]} onRead={vi.fn()} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage to read" }));
    await waitFor(() => expect(mediaInspect).toHaveBeenCalled());
    expect(screen.getByRole("button", { name: "Start restore" })).toBeEnabled();
  });

  it("names every Tape that a Restore still needs", async () => {
    mediaList.mockReturnValue(call({ media: [tape, Media.create({ ...tape, id: 5n, name: "Yearly Tape", identity: "TAPE05" })] }));
    render(<ReadMediaDialog mediaIDs={[4n, 5n]} onRead={vi.fn()} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage to read" }));
    expect(await screen.findByText("Tape: Quarterly Tape", { selector: "strong" })).toBeInTheDocument();
    expect(screen.getByText("Tape: Yearly Tape", { selector: "strong" })).toBeInTheDocument();
  });

  it("retains both storage types for a Restore with candidates on both", async () => {
    mediaList.mockReturnValue(call({ media: [tape, volume] }));
    render(<ReadMediaDialog mediaIDs={[4n, 1n]} onRead={vi.fn()} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage to read" }));
    expect(await screen.findByText("Volume: Review HDD")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
    await userEvent.click(screen.getByRole("option", { name: "Tape" }));
    expect(await screen.findByText("Tape: Quarterly Tape", { selector: "strong" })).toBeInTheDocument();
    await waitFor(() => expect(screen.getByRole("button", { name: "Start restore" })).toBeEnabled());
  });

  it("ignores a closed dialog's late Media response when reopened", async () => {
    let resolve!: (value: { media: Media[] }) => void;
    mediaList.mockReturnValueOnce({
      response: new Promise((done) => {
        resolve = done;
      }),
    });
    render(<ReadMediaDialog mediaIDs={[4n]} onRead={vi.fn()} />);
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage to read" }));
    expect(screen.getByRole("status")).toHaveTextContent("Loading required Media");
    expect(screen.getByRole("button", { name: "Start restore" })).toBeDisabled();
    await userEvent.click(screen.getByRole("button", { name: "Cancel" }));
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage to read" }));
    expect(await screen.findByText("Tape: Quarterly Tape", { selector: "strong" })).toBeInTheDocument();
    await act(async () => resolve({ media: [volume] }));
    expect(screen.getByText("Tape: Quarterly Tape", { selector: "strong" })).toBeInTheDocument();
    expect(screen.queryByText("Required Media is missing from the Library.")).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Start restore" })).toBeEnabled();
  });
});
