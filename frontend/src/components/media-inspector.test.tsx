import { MediaInspectResult } from "./media-inspect";
import { InspectMediaResponse } from "@/entity";
import { contentTime } from "./content-status";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router";
import { beforeEach, expect, it, vi } from "vitest";
import { Media, MediaAccess, MediaKind, Position, PositionHealth, PreviewAvailability, ScanContentChoice, ScanVanishedChoice } from "@/entity";
import { formatFilesize } from "@/tools";
import { MediaInspector } from "./media-inspector";
import { tapeProfile } from "@/test/media-profile";
import { seriesMember, seriesReply } from "@/test/media-series";

const { copies, mediaList, listPositions, resolveDifferences, preview, inspectSeries, listTapeWrites } = vi.hoisted(() => ({
  listTapeWrites: vi.fn(),
  inspectSeries: vi.fn(),
  copies: vi.fn(),
  mediaList: vi.fn(),
  listPositions: vi.fn(),
  resolveDifferences: vi.fn(),
  preview: vi.fn(),
}));
vi.mock("@/api", async (original) => ({
  ...(await original<typeof import("@/api")>()),
  filesCli: { listCopies: copies },
  mediaCli: { list: mediaList, listPositions, resolveDifferences, inspectSeries, listTapeWrites },
  previewCli: { get: preview },
}));
const call = (value: unknown) => ({ response: Promise.resolve(value) });
const signature = new Uint8Array([1, 2]);
const position = Position.create({
  id: 7n,
  mediaId: 3n,
  path: "Camera A/photo.jpg",
  sizeBytes: 942n,
  mode: 0o644n,
  mtimeNs: 1787000000000000000n,
  writtenAtNs: 1787216640000000000n,
  sha256: new Uint8Array([9]),
  signature,
  health: PositionHealth.HEALTHY,
  checkedAtNs: 1789910806384000000n,
  healthJobId: 12n,
});
const positionRow = { id: "3:Camera A/photo.jpg", name: "photo.jpg", position, detailsAvailable: true };
const media = Media.create({
  id: 3n,
  kind: MediaKind.VOLUME,
  identity: "2ff9fb24-83d9-4a39-a32b-6434bb66d902",
  name: "Archive HDD",
  capabilities: { read: MediaAccess.CONCURRENT_RANDOM, write: MediaAccess.RANDOM },
  profile: { kind: { oneofKind: "volume", volume: { sequentialWrite: true } }, type: "HM-SMR", serialNumber: "REVIEW-HDD-001" },
  createdAtNs: 1789910806000000000n,
  capacityBytes: 2199023255552n,
  writtenBytes: 9562n,
});
const mediaRow = { id: "3", name: "Archive HDD", isDir: true, isMedia: true as const, media };
/** The value beside one fact label in the Position summary. */
const fact = (label: string) => screen.getByText(label, { selector: "dt" }).nextElementSibling;

beforeEach(() => {
  vi.clearAllMocks();
  copies.mockReturnValue(call({ positions: [], hasMore: false }));
  mediaList.mockReturnValue(call({ media: [] }));
  listPositions.mockReturnValue(call({ positions: [], hasMore: false }));
  preview.mockReturnValue(call({ availability: PreviewAvailability.NOT_GENERATED, assets: [] }));
  listTapeWrites.mockReturnValue(call({ reports: [], hasMore: false }));
});

it("details one Position from the row the list already has", async () => {
  const { container } = render(<MediaInspector selection={positionRow} media={mediaRow} />, { wrapper: MemoryRouter });

  expect(container.querySelector(".detail-surface-preview")).toBeInTheDocument();
  expect(container.querySelector(".detail-surface-header")).toBeInTheDocument();
  expect(screen.getByTitle("photo.jpg")).toBeInTheDocument();
  expect(screen.getByText("Archive HDD · Volume")).toBeInTheDocument();
  expect(screen.getByText("Camera A/photo.jpg")).toBeInTheDocument();
  expect(fact("Size")).toHaveTextContent("942 B");
  // A copy that records no stored size occupies its size on Media.
  expect(fact("Size on Media")).toHaveTextContent("942 B");
  expect(screen.getByText("644")).toBeInTheDocument();
  expect(screen.getByText("Modified")).toBeInTheDocument();
  expect(screen.getByText("Written")).toBeInTheDocument();
  expect(screen.getAllByText(/Healthy/).length).toBeGreaterThan(0);
  expect(screen.getByRole("link", { name: "Check results" })).toHaveAttribute("href", "/jobs/12");
  // The content-addressed reads use the Signature the Position records, with no File identity.
  expect(preview).toHaveBeenCalledWith({ signature }, { abort: expect.any(AbortSignal) });
  await waitFor(() => expect(copies).toHaveBeenCalledWith({ signature, afterId: 0n, limit: 20 }));
  expect(await screen.findByRole("region", { name: "Archived copies" })).toBeInTheDocument();
});

it("shows the stored size of a compressed copy as its Size on Media", () => {
  const compressed = Position.create({ ...position, storedSizeBytes: 300n });
  render(<MediaInspector selection={{ ...positionRow, position: compressed }} media={mediaRow} />, { wrapper: MemoryRouter });
  expect(fact("Size")).toHaveTextContent("942 B");
  expect(fact("Size on Media")).toHaveTextContent("300 B");
});

it("shows a Disc's filesystem label among its profile facts", () => {
  const disc = {
    ...mediaRow,
    media: Media.create({
      id: 4n,
      kind: MediaKind.DISC,
      identity: "2026-11-24-10-11-12-34",
      name: "D000004",
      profile: { kind: { oneofKind: "disc", disc: {} }, label: "D000004" },
    }),
  };
  render(<MediaInspector selection={{ ...disc, id: "4", name: "D000004" }} />, { wrapper: MemoryRouter });

  expect(screen.getByText("Filesystem label", { selector: "dt" }).nextElementSibling).toHaveTextContent("D000004");
});

it("details the selected Media", () => {
  const { container } = render(<MediaInspector selection={mediaRow} />, { wrapper: MemoryRouter });

  expect(container.querySelector(".detail-surface-header")).toBeInTheDocument();
  expect(container.querySelector(".detail-surface-preview")).not.toBeInTheDocument();
  expect(screen.getByTitle("Archive HDD")).toBeInTheDocument();
  expect(screen.getByText("2ff9fb24-83d9-4a39-a32b-6434bb66d902")).toBeInTheDocument();
  expect(screen.getByText("REVIEW-HDD-001")).toBeInTheDocument();
  // The stored profile type sits in Technical details beside the serial number.
  expect(within(container.querySelector(".file-detail-technical") as HTMLElement).getByText("Type", { selector: "dt" }).nextElementSibling).toHaveTextContent(
    "HM-SMR",
  );
  expect(screen.getByText("concurrent random read · random write")).toBeInTheDocument();
  expect(screen.queryByText("Restore required")).not.toBeInTheDocument();
  expect(screen.getByText(formatFilesize(media.capacityBytes))).toBeInTheDocument();
  expect(screen.getByText(formatFilesize(media.writtenBytes))).toBeInTheDocument();
  // A Media has no content of its own, so nothing asks for a Preview or copies.
  expect(preview).not.toHaveBeenCalled();
  expect(copies).not.toHaveBeenCalled();
});

it("details a member's Media series and links to it", async () => {
  inspectSeries.mockReturnValue(call(seriesReply()));
  const member = seriesMember(2, { closing: true, lost: true }).media!;
  const page = render(<MediaInspector selection={{ ...mediaRow, id: "12", name: member.name, media: member }} />, { wrapper: MemoryRouter });
  const section = screen.getByRole("region", { name: "Media series" });
  expect(await within(section).findByRole("link", { name: "Photos 2026" })).toHaveAttribute("href", "/media/series/5");
  expect(fact("Series number")).toHaveTextContent("2");
  expect(fact("State")).toHaveTextContent("Sealed · Closing Media · Lost");
  expect(fact("Parity on Media")).toHaveTextContent("1/2");
  expect(fact("Damaged, missing or unreadable parity shards")).toHaveTextContent("0");
  page.unmount();
  // A shard that a Media Scan found damaged shows on the Media that holds it.
  inspectSeries.mockReturnValue(call(seriesReply({ members: [seriesMember(2, {}, 2, 1)] })));
  const holder = render(<MediaInspector selection={{ ...mediaRow, id: "12", name: member.name, media: member }} />, { wrapper: MemoryRouter });
  await waitFor(() => expect(fact("Damaged, missing or unreadable parity shards")).toHaveTextContent("1"));
  holder.unmount();
  // A Media outside a series reads none.
  inspectSeries.mockClear();
  render(<MediaInspector selection={mediaRow} />, { wrapper: MemoryRouter });
  expect(screen.queryByRole("region", { name: "Media series" })).not.toBeInTheDocument();
  expect(inspectSeries).not.toHaveBeenCalled();
});

it("keeps a member's own facts while its series cannot be read", async () => {
  inspectSeries.mockImplementationOnce(() => ({ response: Promise.reject(new Error("Series offline")) })).mockReturnValue(call(seriesReply()));
  const member = seriesMember(1).media!;
  render(<MediaInspector selection={{ ...mediaRow, id: "11", name: member.name, media: member }} />, { wrapper: MemoryRouter });
  expect(await screen.findByText("Series offline")).toBeInTheDocument();
  expect(fact("Series number")).toHaveTextContent("1");
  expect(fact("Parity on Media")).toHaveTextContent("—");
  await userEvent.click(screen.getByRole("button", { name: "Retry" }));
  await waitFor(() => expect(fact("Parity on Media")).toHaveTextContent("2/2"));
});

it("warns about a copy normal Restore will not use", () => {
  const damaged = Position.create({ ...position, health: PositionHealth.DAMAGED });
  render(<MediaInspector selection={{ ...positionRow, position: damaged }} media={mediaRow} />, { wrapper: MemoryRouter });
  expect(screen.getByText(/Not used by normal Restore/)).toBeInTheDocument();
});

it("renders ns Media dates and distinguishes an optional epoch write from an absent write", () => {
  const reply = InspectMediaResponse.create({ media, lastWrittenAtNs: 0n });
  const view = render(<MediaInspectResult reply={reply} loading={false} />);
  expect(screen.queryByText(/Created/)).not.toBeInTheDocument();
  expect(screen.getByText(new RegExp(`last written ${contentTime(0n)}$`))).toBeInTheDocument();
  view.rerender(<MediaInspectResult reply={InspectMediaResponse.create({ media })} loading={false} />);
  expect(screen.queryByText(/last written/)).not.toBeInTheDocument();
});

it("preserves zero sentinels for unrecorded Position times", () => {
  const unchecked = Position.create({ ...position, mtimeNs: 0n, writtenAtNs: 0n, checkedAtNs: 0n });
  render(<MediaInspector selection={{ ...positionRow, position: unchecked }} media={mediaRow} />, { wrapper: MemoryRouter });
  expect(screen.queryByText(/Checked/)).not.toBeInTheDocument();
  expect(screen.getAllByText("Date unknown")).toHaveLength(2);
});

it("renders no stray zero for a never-checked Position", () => {
  const never = Position.create({ ...position, checkedAtNs: 0n, healthJobId: 0n });
  const { container } = render(<MediaInspector selection={{ ...positionRow, position: never }} media={mediaRow} />, { wrapper: MemoryRouter });
  expect(container.querySelector(".file-detail-summary + p")).toBeNull();
  expect(screen.queryByText("0")).toBeNull();
});

it("asks for nothing when nothing is selected", () => {
  render(<MediaInspector />, { wrapper: MemoryRouter });
  expect(screen.getByText("Select a Media or Position")).toBeInTheDocument();
  expect(preview).not.toHaveBeenCalled();
  expect(copies).not.toHaveBeenCalled();
});

it("states that a Position without a Signature cannot match its copies", () => {
  const unsigned = Position.create({ ...position, signature: new Uint8Array() });
  render(<MediaInspector selection={{ ...positionRow, position: unsigned }} media={mediaRow} />, { wrapper: MemoryRouter });
  expect(screen.getByText(/records no Signature/)).toBeInTheDocument();
  expect(preview).not.toHaveBeenCalled();
  expect(copies).not.toHaveBeenCalled();
});

it.each([
  { saved: false, label: "Off" },
  { saved: true, label: "On" },
])("shows stored Tape encryption as $label and asks only for the Tape's writes", async ({ saved, label }) => {
  const selected = Media.create({
    id: 8n,
    encryptionKeySaved: saved,
    kind: MediaKind.TAPE,
    identity: "ABC123",
    name: "Tar Tape",
    profile: {
      kind: {
        oneofKind: "tape",
        tape: tapeProfile("tar_pax_v1"),
      },
    },
  });
  render(<MediaInspector selection={{ id: "8", name: "Tar Tape", isDir: true, isMedia: true, media: selected }} />, { wrapper: MemoryRouter });
  expect(screen.getByText("Format").nextElementSibling).toHaveTextContent(/^Tar$/);
  expect(screen.queryByText("Format ID")).not.toBeInTheDocument();
  expect(screen.getByText("Variable")).toBeVisible();
  expect(screen.getByText(formatFilesize(262144))).toBeVisible();
  expect(screen.queryAllByText("Off")).toHaveLength(saved ? 0 : 1);
  expect(screen.getByText("Encryption").nextElementSibling).toHaveTextContent(label);
  expect(screen.getByRole("link", { name: "Device settings" })).toHaveAttribute("href", "/settings/devices");
  expect(await screen.findByText("No write records yet.")).toBeVisible();
  expect(listTapeWrites.mock.calls[0][0].id).toBe(8n);
  expect(mediaList).not.toHaveBeenCalled();
});

const pendingPositions = [
  Position.create({ id: 21n, mediaId: 3n, path: "a/edited.txt", health: PositionHealth.PENDING_CHANGED }),
  Position.create({ id: 22n, mediaId: 3n, path: "b/gone.txt", health: PositionHealth.PENDING_VANISHED }),
];

it("offers no Resolve differences action while the Volume has no pending copy", async () => {
  render(<MediaInspector selection={mediaRow} />, { wrapper: MemoryRouter });
  expect(listTapeWrites).not.toHaveBeenCalled();
  await waitFor(() =>
    expect(listPositions).toHaveBeenCalledWith({ id: 3n, directory: "", health: [PositionHealth.PENDING_CHANGED, PositionHealth.PENDING_VANISHED], limit: 1n }),
  );
  expect(screen.queryByRole("button", { name: "Resolve differences…" })).not.toBeInTheDocument();
});

it("offers Resolve differences when the probe fails, and the dialog reads the pending copies itself", async () => {
  listPositions.mockReturnValueOnce({ response: Promise.reject(new Error("unavailable")) });
  listPositions.mockReturnValue(call({ positions: pendingPositions, hasMore: false }));
  render(<MediaInspector selection={mediaRow} />, { wrapper: MemoryRouter });

  await userEvent.click(await screen.findByRole("button", { name: "Resolve differences…" }));
  const dialog = await screen.findByRole("dialog");
  expect(await within(dialog).findByText("a/edited.txt")).toBeInTheDocument();
});

it("resolves pending differences by the kinds the user chose and refreshes afterwards", async () => {
  listPositions.mockReturnValue(call({ positions: pendingPositions, hasMore: false }));
  resolveDifferences.mockReturnValue(call({ positionCount: 1n }));
  const onResolved = vi.fn();
  render(<MediaInspector selection={mediaRow} onResolved={onResolved} />, { wrapper: MemoryRouter });

  await userEvent.click(await screen.findByRole("button", { name: "Resolve differences…" }));
  const dialog = await screen.findByRole("dialog");
  expect(await within(dialog).findByText("a/edited.txt")).toBeInTheDocument();
  expect(within(dialog).getByText("b/gone.txt")).toBeInTheDocument();
  expect(within(dialog).getByText("Changed, pending")).toBeInTheDocument();
  expect(within(dialog).getByText("Gone, pending")).toBeInTheDocument();
  expect(listPositions).toHaveBeenLastCalledWith({
    id: 3n,
    directory: "",
    health: [PositionHealth.PENDING_CHANGED, PositionHealth.PENDING_VANISHED],
    limit: 100n,
    afterPath: undefined,
  });

  // Nothing is chosen in advance, so nothing can be submitted.
  const submit = within(dialog).getByRole("button", { name: "Resolve" });
  expect(submit).toBeDisabled();
  await userEvent.click(within(dialog).getByRole("radio", { name: "These are problems: mark them missing and keep their records" }));
  expect(submit).toBeEnabled();
  await userEvent.click(submit);

  // The unchosen kind stays pending.
  expect(resolveDifferences).toHaveBeenCalledWith({ id: 3n, changed: ScanContentChoice.UNSPECIFIED, vanished: ScanVanishedChoice.MARK_MISSING });
  await waitFor(() => expect(onResolved).toHaveBeenCalledOnce());
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
});

it("keeps the dialog open and says why when resolving fails", async () => {
  listPositions.mockReturnValue(call({ positions: pendingPositions, hasMore: false }));
  resolveDifferences.mockImplementation(() => ({ response: Promise.reject(new Error("Media is busy")) }));
  const onResolved = vi.fn();
  render(<MediaInspector selection={mediaRow} onResolved={onResolved} />, { wrapper: MemoryRouter });
  await userEvent.click(await screen.findByRole("button", { name: "Resolve differences…" }));
  const dialog = await screen.findByRole("dialog");
  await userEvent.click(within(dialog).getByRole("radio", { name: "These are my own edits: take the current content" }));
  await userEvent.click(within(dialog).getByRole("button", { name: "Resolve" }));
  expect(await within(dialog).findByText("Media is busy")).toBeInTheDocument();
  expect(onResolved).not.toHaveBeenCalled();
});
