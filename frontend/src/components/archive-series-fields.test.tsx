import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router";
import { beforeEach, describe, expect, it, vi } from "vitest";
import {
  ArchiveWriteMode,
  CompressionLevel,
  DeviceKind,
  DeviceSettings,
  DeviceState,
  InspectDeviceResponse,
  Job,
  JobKind,
  JobStatus,
  Media,
  MediaKind,
  MediaSeries,
  SeriesWriteState,
  SettingsValue,
  type InspectSeriesResponse,
} from "@/entity";
import { photosSeries, seriesMember, seriesReply } from "@/test/media-series";
import { tapeProfile } from "@/test/media-profile";

const mocks = vi.hoisted(() => ({
  getProgress: vi.fn(),
  writeMedia: vi.fn(),
  listDevices: vi.fn(),
  inspect: vi.fn(),
  inspectDevice: vi.fn(),
  list: vi.fn(),
  listSeries: vi.fn(),
  inspectSeries: vi.fn(),
  createSeries: vi.fn(),
  settings: vi.fn(),
}));
vi.mock("@/api", async (original) => ({
  volumeSpaceLabel: (await original<typeof import("@/api")>()).volumeSpaceLabel,
  archiveJobCli: { getProgress: mocks.getProgress, writeMedia: mocks.writeMedia },
  mediaCli: {
    listDevices: mocks.listDevices,
    inspect: mocks.inspect,
    inspectDevice: mocks.inspectDevice,
    list: mocks.list,
    listSeries: mocks.listSeries,
    inspectSeries: mocks.inspectSeries,
    createSeries: mocks.createSeries,
  },
  settingsCli: { get: mocks.settings },
}));
import { WriteMediaDialog } from "./archive-media-dialog";

const call = (value: unknown) => ({ response: Promise.resolve(value) });
const failure = (message: string) => ({ response: Promise.reject(new Error(message)) });
const gib = 1n << 30n;
const blankDisk = "/dev/disk/by-id/ata-BLANK";
const job = Job.create({ id: 20n, kind: JobKind.ARCHIVE, status: JobStatus.READY });
const documents = MediaSeries.create({ ...photosSeries, id: 6n, name: "Documents" });

/** The replies of InspectSeries by series ID. */
const series = (replies: Record<string, InspectSeriesResponse>) =>
  mocks.inspectSeries.mockImplementation(({ id }: { id: bigint }) => call(replies[String(id)]));
/** What the Hard disk holds: nothing, or the Volume of a registered Media. */
const disk = (media?: Media) =>
  mocks.inspect.mockReturnValue(
    call({
      identity: media?.identity ?? "",
      media,
      fileCount: 0n,
      profile: { type: "hdd", serialNumber: "", label: "", kind: { oneofKind: "volume", volume: {} } },
      recommendedScriptGroup: "ext4",
      signatures: [],
      defaultName: "",
    }),
  );
/** Makes the Job one that closes the series. */
const closesSeries = () => {
  mocks.getProgress.mockReturnValue(call({ closeSeriesId: 5n, nextClosingMedia: 1 }));
};

beforeEach(() => {
  vi.resetAllMocks();
  mocks.getProgress.mockReturnValue(call({ defaultSeriesId: 5n, nextClosingMedia: 0 }));
  mocks.writeMedia.mockReturnValue(call({}));
  mocks.listDevices.mockReturnValue(
    call({
      devices: [
        { device: blankDisk, busy: false, detail: "", kind: DeviceKind.VOLUME, state: DeviceState.USABLE, capacityBytes: 600n * gib },
        { device: "/dev/nst0", busy: false, detail: "", kind: DeviceKind.TAPE },
      ],
      scriptGroups: [{ name: "ext4", types: ["hdd"], canFormat: true }],
    }),
  );
  mocks.inspectDevice.mockReturnValue(call(InspectDeviceResponse.create({ writable: true })));
  mocks.list.mockReturnValue(call({ media: [], hasMore: false }));
  mocks.listSeries.mockReturnValue(call({ series: [documents, photosSeries], hasMore: false }));
  const device = DeviceSettings.create({
    builtinCompression: { enabled: false, algorithm: "zstd", level: CompressionLevel.DEFAULT, workers: 4, frameSizeMib: 16 },
  });
  mocks.settings.mockReturnValue(call({ value: SettingsValue.create({ value: { oneofKind: "device", device } }) }));
  series({ 5: seriesReply(), 6: seriesReply({ series: documents, members: [] }) });
  disk();
});

const open = async () => {
  render(<WriteMediaDialog job={job} />, { wrapper: MemoryRouter });
  await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
};
const chooseDisk = async () => {
  await userEvent.click(await screen.findByRole("combobox", { name: "Hard disk" }));
  await userEvent.click(await screen.findByRole("option", { name: /ata-BLANK/ }));
  await screen.findByRole("combobox", { name: "Script group" });
};
const chooseTape = async () => {
  await userEvent.click(screen.getByRole("combobox", { name: "Storage type" }));
  await userEvent.click(screen.getByRole("option", { name: "Tape" }));
  await screen.findByRole("textbox", { name: "Tape barcode" });
};
const confirmDisk = () => userEvent.type(screen.getByRole("textbox", { name: "Confirm FORMAT device name" }), blankDisk);
const select = () => screen.findByRole("combobox", { name: "Media series" });
/** The clear button shows once the field has focus. */
const clear = async () => {
  await userEvent.click(await select());
  await userEvent.click(screen.getByRole("button", { name: "Clear" }));
};
const start = () => screen.getByRole("button", { name: "Start archive" });
const written = () => mocks.writeMedia.mock.calls[0][0].target;

describe("the Media series of a new Media", () => {
  it("preselects the default series and joins it, sealing the last member", async () => {
    const last = seriesMember(3, { writeState: SeriesWriteState.WRITING });
    series({ 5: seriesReply({ members: [seriesMember(1), seriesMember(2), last] }) });
    await open();
    await chooseDisk();
    await waitFor(async () => expect(await select()).toHaveValue("Photos 2026 · 4+2 · shard size 100 GB"));
    expect(screen.getByText("The new Media gets series number 4.")).toBeVisible();
    expect(screen.getByText("Photos tape 3 (series number 3) is not sealed. This write seals it, and it takes no more writes.")).toBeVisible();
    await confirmDisk();
    await userEvent.click(start());
    await waitFor(() => expect(mocks.writeMedia).toHaveBeenCalledOnce());
    expect(written()).toMatchObject({ kind: MediaKind.VOLUME, mode: ArchiveWriteMode.FORMAT, seriesId: 5n });
  });

  it("says nothing about sealing when the last member is sealed or lost", async () => {
    series({ 5: seriesReply({ members: [seriesMember(1, { writeState: SeriesWriteState.WRITING, lost: true })] }) });
    await open();
    await chooseDisk();
    await screen.findByText("The new Media gets series number 2.");
    expect(screen.queryByText(/is not sealed/)).not.toBeInTheDocument();
  });

  it("offers open series only and keeps the user's choice over the default", async () => {
    await open();
    await chooseDisk();
    const input = await select();
    await waitFor(() => expect(input).toHaveValue("Photos 2026 · 4+2 · shard size 100 GB"));
    await userEvent.clear(input);
    await userEvent.type(input, "o");
    expect(await screen.findByRole("option", { name: /^Documents/ })).toBeVisible();
    expect(mocks.listSeries).toHaveBeenLastCalledWith(expect.objectContaining({ openOnly: true }), expect.anything());
    await userEvent.click(screen.getByRole("option", { name: /^Documents/ }));
    // Another storage type keeps the choice.
    await chooseTape();
    await waitFor(async () => expect(await select()).toHaveValue("Documents · 4+2 · shard size 100 GB"));
    await userEvent.type(screen.getByRole("textbox", { name: "Tape barcode" }), "DOC001");
    await userEvent.type(screen.getByRole("textbox", { name: "Confirm FORMAT barcode" }), "DOC001");
    await waitFor(() => expect(start()).toBeEnabled());
    await userEvent.click(start());
    await waitFor(() => expect(written()).toMatchObject({ kind: MediaKind.TAPE, seriesId: 6n }));
  });

  it("joins no series after the user clears the default", async () => {
    await open();
    await chooseDisk();
    const input = await select();
    await waitFor(() => expect(input).toHaveValue("Photos 2026 · 4+2 · shard size 100 GB"));
    await clear();
    expect(input).toHaveValue("");
    await confirmDisk();
    await userEvent.click(start());
    await waitFor(() => expect(mocks.writeMedia).toHaveBeenCalledOnce());
    expect(written().seriesId).toBeUndefined();
  });

  it("leaves the select empty without a default and reads the default again at each opening", async () => {
    mocks.getProgress.mockReturnValueOnce(call({}));
    await open();
    await chooseDisk();
    expect(await select()).toHaveValue("");
    expect(mocks.inspectSeries).not.toHaveBeenCalled();
    await confirmDisk();
    expect(start()).toBeEnabled();
    await userEvent.click(screen.getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage" }));
    await chooseDisk();
    await waitFor(async () => expect(await select()).toHaveValue("Photos 2026 · 4+2 · shard size 100 GB"));
  });

  it("creates a series sized from the Hard disk's capacity and selects it", async () => {
    mocks.createSeries.mockReturnValue(call({ series: documents }));
    await open();
    await chooseDisk();
    await userEvent.click(screen.getByRole("button", { name: "Create…" }));
    const dialog = await screen.findByRole("dialog", { name: "Create Media series" });
    expect(within(dialog).getByRole("spinbutton", { name: /^Estimated capacity/ })).toHaveValue(600);
    await userEvent.type(within(dialog).getByRole("textbox", { name: "Name" }), "Documents");
    await userEvent.click(within(dialog).getByRole("button", { name: "Create" }));
    await waitFor(async () => expect(await select()).toHaveValue("Documents · 4+2 · shard size 100 GB"));
    expect(await screen.findByText("The new Media gets series number 1.")).toBeVisible();
    expect(mocks.writeMedia).not.toHaveBeenCalled();
  });

  it("stops before the write and says what to configure while a scratch directory is not configured", async () => {
    series({ 5: seriesReply({ parityShardScratchBytes: undefined }) });
    await open();
    await chooseDisk();
    expect(await screen.findByText(/set paths\.data_shard_scratch and paths\.parity_shard_scratch in config\.yaml and restart the service/)).toBeVisible();
    await confirmDisk();
    expect(start()).toBeDisabled();
    // Without a series the write needs no scratch.
    await clear();
    expect(start()).toBeEnabled();
  });

  it("warns about another kind and about plaintext beside encrypted Tapes, and still allows the write", async () => {
    series({ 5: seriesReply({ members: [seriesMember(1, { encryptionKeySaved: true })] }) });
    await open();
    await chooseDisk();
    expect(await screen.findByText(/^This Media is Volume, and the series has Tape\./)).toBeVisible();
    expect(screen.getByText(/^This Media is not encrypted\./)).toBeVisible();
    await confirmDisk();
    expect(start()).toBeEnabled();
    // A Tape matches the other members and is formatted with a key.
    await chooseTape();
    expect(screen.queryByText(/^This Media is/)).not.toBeInTheDocument();
  });

  it("does not start a write into a series that is being closed", async () => {
    series({ 5: seriesReply({ members: [seriesMember(1), seriesMember(2, { closing: true })] }) });
    await open();
    await chooseDisk();
    expect(await screen.findByText("This series is being closed and accepts no more members.")).toBeVisible();
    await confirmDisk();
    expect(start()).toBeDisabled();
  });

  it("warns that the parity computation failed and leaves the write to the server", async () => {
    series({ 5: seriesReply({ computation: { group: 2n, doneBytes: 0n, totalBytes: 1n, error: "no space left on device" } }) });
    await open();
    await chooseDisk();
    expect(
      await screen.findByText(/^Computing parity for this series failed: no space left on device\. The next write to the series tries again/),
    ).toBeVisible();
    await confirmDisk();
    expect(start()).toBeEnabled();
  });

  it("waits with a new Media until its default series is known", async () => {
    mocks.getProgress.mockImplementationOnce(() => failure("Progress offline"));
    await open();
    expect(await screen.findByText("Progress offline")).toBeVisible();
    await chooseDisk();
    await confirmDisk();
    expect(start()).toBeDisabled();
    await userEvent.click(screen.getByRole("button", { name: "Retry" }));
    await waitFor(async () => expect(await select()).toHaveValue("Photos 2026 · 4+2 · shard size 100 GB"));
    expect(start()).toBeEnabled();
  });
});

describe("an APPEND to a member", () => {
  const volume = (init: Parameters<typeof Media.create>[0] = {}) =>
    seriesMember(3, { kind: MediaKind.VOLUME, identity: "uuid-3", writeState: SeriesWriteState.WRITING, ...init }).media!;

  it("shows its series without a choice and sends none", async () => {
    disk(volume());
    await open();
    await chooseDisk();
    expect(await screen.findByText("Media series Photos 2026, series number 3.")).toBeVisible();
    expect(screen.queryByRole("combobox", { name: "Media series" })).not.toBeInTheDocument();
    await userEvent.click(start());
    await waitFor(() => expect(mocks.writeMedia).toHaveBeenCalledOnce());
    expect(written()).toMatchObject({ mode: ArchiveWriteMode.APPEND });
    expect(written().seriesId).toBeUndefined();
  });

  it.each([
    { state: "sealed", init: { writeState: SeriesWriteState.SEALED }, reason: "This Media is sealed and takes no more data." },
    { state: "lost", init: { lost: true }, reason: "This Media is marked lost and takes no more data." },
    { state: "closing", init: { closing: true }, reason: "This Media is a closing Media and holds only parity shards." },
  ])("refuses a $state member with the reason", async ({ init, reason }) => {
    disk(volume(init));
    await open();
    await chooseDisk();
    expect(await screen.findByText(reason)).toBeVisible();
    expect(start()).toBeDisabled();
  });

  it("refuses a sealed Tape found by its barcode", async () => {
    const media = Media.create({ ...seriesMember(2).media!, identity: "PHT002", profile: { kind: { oneofKind: "tape", tape: tapeProfile("tar_pax_v1") } } });
    mocks.list.mockReturnValue(call({ media: [media], hasMore: false }));
    await open();
    await chooseTape();
    await userEvent.click(screen.getByRole("combobox", { name: "Tape action" }));
    await userEvent.click(screen.getByRole("option", { name: "APPEND" }));
    await userEvent.type(screen.getByRole("textbox", { name: "Tape barcode" }), "PHT002");
    await userEvent.click(screen.getByRole("button", { name: "Check Tape" }));
    expect(await screen.findByText("This Media is sealed and takes no more data.")).toBeVisible();
    expect(start()).toBeDisabled();
  });

  it("does not wait for the series of a Media outside one", async () => {
    mocks.getProgress.mockImplementation(() => failure("Progress offline"));
    disk(Media.create({ id: 9n, kind: MediaKind.VOLUME, identity: "uuid-9", name: "Plain disk" }));
    await open();
    await chooseDisk();
    expect(start()).toBeEnabled();
    expect(mocks.inspectSeries).not.toHaveBeenCalled();
  });
});

describe("the write of a Job that closes a series", () => {
  beforeEach(closesSeries);

  it("names the series and the next closing Media instead of a choice", async () => {
    await open();
    expect(
      await screen.findByText(
        "This Job closes the Media series Photos 2026. Next is closing Media 1 of 2, a new Media that holds up to 400 GB of parity shards.",
      ),
    ).toBeVisible();
    await chooseDisk();
    expect(screen.queryByRole("combobox", { name: "Media series" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Create…" })).not.toBeInTheDocument();
    expect(screen.queryByText(/is not sealed/)).not.toBeInTheDocument();
    await confirmDisk();
    await userEvent.click(start());
    await waitFor(() => expect(mocks.writeMedia).toHaveBeenCalledOnce());
    expect(written()).toMatchObject({ mode: ArchiveWriteMode.FORMAT });
    // The Job names the series itself.
    expect(written().seriesId).toBeUndefined();
  });

  it("takes the next closing Media from the Job", async () => {
    mocks.getProgress.mockReturnValue(call({ closeSeriesId: 5n, nextClosingMedia: 2 }));
    await open();
    expect(await screen.findByText(/Next is closing Media 2 of 2, a new Media that holds up to 500 GB/)).toBeVisible();
  });

  it("offers only FORMAT and refuses a registered Media", async () => {
    disk(Media.create({ id: 9n, kind: MediaKind.VOLUME, identity: "uuid-9", name: "Plain disk" }));
    await open();
    await chooseDisk();
    expect(await screen.findByText("This Media is registered in the Library. A closing Media must be new.")).toBeVisible();
    expect(start()).toBeDisabled();
    mocks.list.mockReturnValue(call({ media: [Media.create({ id: 8n, kind: MediaKind.TAPE, identity: "ABC123", name: "Old tape" })], hasMore: false }));
    await chooseTape();
    await userEvent.click(screen.getByRole("combobox", { name: "Tape action" }));
    expect(screen.queryByRole("option", { name: "APPEND" })).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("option", { name: "FORMAT" }));
    await userEvent.type(screen.getByRole("textbox", { name: "Tape barcode" }), "ABC123");
    await userEvent.type(screen.getByRole("textbox", { name: "Confirm FORMAT barcode" }), "ABC123");
    await userEvent.click(screen.getByRole("button", { name: "Check Tape" }));
    expect(await screen.findByText("This Media is registered in the Library. A closing Media must be new.")).toBeVisible();
    expect(start()).toBeDisabled();
  });

  it("formats an unregistered Hard disk that has a filesystem", async () => {
    mocks.inspect.mockReturnValue(
      call({
        identity: "uuid-old",
        fileCount: 0n,
        profile: { type: "hdd", serialNumber: "", label: "", kind: { oneofKind: "volume", volume: {} } },
        recommendedScriptGroup: "ext4",
        signatures: [],
        defaultName: "",
      }),
    );
    await open();
    await chooseDisk();
    expect(screen.queryByRole("combobox", { name: "Hard disk action" })).not.toBeInTheDocument();
    expect(screen.getByText(/^FORMAT erases the whole Hard disk/)).toBeVisible();
    await confirmDisk();
    await waitFor(() => expect(start()).toBeEnabled());
  });

  it("stops while a scratch directory is not configured", async () => {
    series({ 5: seriesReply({ dataShardScratchBytes: undefined }) });
    await open();
    expect(await screen.findByText(/set paths\.data_shard_scratch and paths\.parity_shard_scratch in config\.yaml and restart the service/)).toBeVisible();
    await chooseDisk();
    await confirmDisk();
    expect(start()).toBeDisabled();
  });
});
