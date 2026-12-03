import { MediaInspectResult } from "./media-inspect";
import { InspectMediaResponse } from "@/entity";
import { contentTime } from "./content-status";
import { render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { beforeEach, expect, it, vi } from "vitest";
import { Media, MediaAccess, MediaKind, Position, PositionHealth, PreviewAvailability } from "@/entity";
import { formatFilesize } from "@/tools";
import { MediaInspector } from "./media-inspector";
import { tapeProfile } from "@/test/media-profile";

const { copies, mediaList, preview } = vi.hoisted(() => ({ copies: vi.fn(), mediaList: vi.fn(), preview: vi.fn() }));
vi.mock("@/api", async (original) => ({
  ...(await original<typeof import("@/api")>()),
  filesCli: { listCopies: copies },
  mediaCli: { list: mediaList },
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
  preview.mockReturnValue(call({ availability: PreviewAvailability.NOT_GENERATED, assets: [] }));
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
  expect(screen.getAllByText("Restore required").length).toBeGreaterThan(0);
  expect(screen.getByText(formatFilesize(media.capacityBytes))).toBeInTheDocument();
  expect(screen.getByText(formatFilesize(media.writtenBytes))).toBeInTheDocument();
  // A Media has no content of its own, so nothing asks for a Preview or copies.
  expect(preview).not.toHaveBeenCalled();
  expect(copies).not.toHaveBeenCalled();
});

it("warns about a copy normal Restore will not use", () => {
  const damaged = Position.create({ ...position, health: PositionHealth.DAMAGED });
  render(<MediaInspector selection={{ ...positionRow, position: damaged }} media={mediaRow} />, { wrapper: MemoryRouter });
  expect(screen.getByText(/Not used by normal Restore/)).toBeInTheDocument();
});

it("renders ns Media dates and distinguishes an optional epoch write from an absent write", () => {
  const reply = InspectMediaResponse.create({ media, lastWrittenAtNs: 0n });
  const view = render(<MediaInspectResult reply={reply} loading={false} />);
  expect(screen.getByText(`Created ${contentTime(media.createdAtNs)}`)).toBeInTheDocument();
  expect(screen.getByText(`Last written ${contentTime(0n)}`)).toBeInTheDocument();
  view.rerender(<MediaInspectResult reply={InspectMediaResponse.create({ media })} loading={false} />);
  expect(screen.queryByText(/Last written/)).not.toBeInTheDocument();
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
])("shows stored Tape encryption as $label without extra reads", ({ saved, label }) => {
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
  expect(screen.getByText("Format ID").nextElementSibling).toHaveTextContent("tar_pax_v1");
  expect(screen.getByText("Variable")).toBeVisible();
  expect(screen.getByText("262144 bytes")).toBeVisible();
  expect(screen.queryAllByText("Off")).toHaveLength(saved ? 0 : 1);
  expect(screen.getByText("Encryption").nextElementSibling).toHaveTextContent(label);
  expect(screen.getByRole("link", { name: "Device settings" })).toHaveAttribute("href", "/settings/devices");
  expect(screen.getByRole("link", { name: "Tar recovery guide" })).toHaveAttribute(
    "href",
    "https://github.com/samuelncui/yatm/blob/v1/docs/operations/tar-tape-recovery.md",
  );
  expect(mediaList).not.toHaveBeenCalled();
});
