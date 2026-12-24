import type { ReactNode } from "react";
import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  Job,
  JobKind,
  JobPhase,
  JobResultOrder,
  JobStatus,
  MediaKind,
  Progress,
  ScanChange,
  ScanEntry,
  ScanFinding,
  ScanPreviewOutcome,
  ScanSeriesResult,
} from "@/entity";
const { getProgress, getCreation, listEntries, cancel, deviceList, deviceInspect } = vi.hoisted(() => ({
  getProgress: vi.fn(),
  getCreation: vi.fn(),
  listEntries: vi.fn(),
  cancel: vi.fn(),
  deviceList: vi.fn(),
  deviceInspect: vi.fn(),
}));
vi.mock("@/api", () => ({
  scanJobCli: { getProgress, getCreation, listEntries },
  mediaCli: { listDevices: deviceList, inspectDevice: deviceInspect },
  jobCli: { cancel },
}));
vi.mock("react-virtuoso", () => ({
  Virtuoso: ({ totalCount = 0, itemContent }: { totalCount?: number; itemContent: (index: number) => ReactNode }) => (
    <div>
      {Array.from({ length: totalCount }, (_, index) => (
        <div key={index}>{itemContent(index)}</div>
      ))}
    </div>
  ),
}));
vi.mock("@/components/job-progress", async (original) => {
  const actual = await original<typeof import("@/components/job-progress")>();
  const { useEffect, useRef } = await import("react");
  return {
    ...actual,
    // The shared card owns the frame, the extra rows and the actions; only the chrome and the
    // visibility reporting of the shell are replaced here.
    JobProgressCard: (props: Parameters<typeof actual.JobProgressCard>[0]) => {
      const onVisibilityChange = useRef(props.onVisibilityChange);
      useEffect(() => onVisibilityChange.current?.(true), []);
      return <actual.JobProgressCard {...props} />;
    },
  };
});
vi.mock("@/tools", async (original) => ({
  ...(await original<typeof import("@/tools")>()),
  useSharedIntersectionObserver: () => false,
}));
vi.mock("react-router", () => ({
  Link: ({ children }: { children?: ReactNode }) => <span>{children}</span>,
  useLocation: () => ({ pathname: "/jobs", search: "" }),
}));
import { ScanCard } from "./job-scan";
const call = (value: unknown) => ({ response: Promise.resolve(value) });
beforeEach(() => {
  vi.clearAllMocks();
  getProgress.mockReturnValue(
    call({ progress: Progress.create({ totalFileCount: 3n, totalBytes: 7n }), addedCount: 1n, changedCount: 1n, removedCount: 1n, processedBytes: 7n }),
  );
  listEntries.mockReturnValue(
    call({ entries: [ScanEntry.create({ id: 1n, path: "added.txt", change: ScanChange.ADDED, sizeBytes: 7n })], hasMore: false, totalEntryCount: 1n }),
  );
  cancel.mockReturnValue(call({}));
  getCreation.mockReturnValue(call({ request: { spec: { target: { kind: MediaKind.VOLUME, device: "/dev/disk/by-id/ata-A" } } } }));
});
afterEach(() => vi.useRealTimers());
describe("Media Scan", () => {
  it("animates a bar only while the Job works and stops it when the Job waits", async () => {
    getProgress.mockReturnValue(call({ progress: Progress.create({ totalKnown: false, copiedFileCount: 2n }), mediaKind: MediaKind.VOLUME }));
    const active = Job.create({ id: 30n, kind: JobKind.SCAN, status: JobStatus.PREPARING, phase: JobPhase.INDEXING });
    const page = render(<ScanCard job={active} />);

    expect(screen.getByRole("progressbar").className).toContain("indeterminate");
    expect(await screen.findByText("2")).toBeInTheDocument();
    expect(screen.queryByText("0:00")).not.toBeInTheDocument();

    // Queuing owns an attempt without transferring bytes, so its bar stays still and Cancel remains.
    page.rerender(<ScanCard job={Job.create({ ...active, phase: JobPhase.QUEUED })} />);
    const bar = screen.getByRole("progressbar");
    expect(bar.className).not.toContain("indeterminate");
    expect(Number(bar.getAttribute("aria-valuenow"))).toBe(0);
    expect(screen.getByRole("button", { name: "Cancel" })).toBeEnabled();
    expect(screen.queryByRole("button", { name: "Delete" })).not.toBeInTheDocument();

    page.rerender(<ScanCard job={Job.create({ ...active, status: JobStatus.COMPLETED, phase: JobPhase.COMPLETED })} />);
    expect(await screen.findByRole("button", { name: "Delete" })).toBeEnabled();
    expect(screen.queryByRole("button", { name: "Cancel" })).not.toBeInTheDocument();
  });

  it("updates elapsed time from each poll and preserves the completed server value", async () => {
    vi.useFakeTimers();
    getProgress
      .mockReturnValueOnce(call({ progress: Progress.create({ totalKnown: true, elapsedMs: 1_000n }) }))
      .mockReturnValueOnce(call({ progress: Progress.create({ totalKnown: true, elapsedMs: 2_000n }) }))
      .mockReturnValue(call({ progress: Progress.create({ totalKnown: true, elapsedMs: 2_000n }) }));
    const active = Job.create({ id: 30n, kind: JobKind.SCAN, status: JobStatus.PREPARING, phase: JobPhase.PROCESSING_CONTENT });
    const page = render(<ScanCard job={active} />);

    await act(async () => {});
    expect(screen.getByTitle("0:01")).toBeInTheDocument();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(2_000);
    });
    expect(screen.getByTitle("0:02")).toBeInTheDocument();

    page.rerender(<ScanCard job={Job.create({ ...active, status: JobStatus.COMPLETED, phase: JobPhase.COMPLETED })} />);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(2_000);
    });
    expect(screen.getByTitle("0:02")).toBeInTheDocument();
    page.unmount();
  });

  it("shows one complete file result view for Location scans without a Media record notice", async () => {
    listEntries.mockReturnValue(
      call({
        entries: [ScanEntry.create({ id: 1n, path: "added.txt", change: ScanChange.ADDED, checkedAtNs: 1700000000123999999n })],
        hasMore: false,
        totalEntryCount: 1n,
      }),
    );
    render(<ScanCard job={Job.create({ id: 30n, kind: JobKind.SCAN, status: JobStatus.COMPLETED })} />);
    await waitFor(() => expect(getProgress).toHaveBeenCalledWith({ id: 30n }, { abort: expect.any(AbortSignal) }));
    expect(screen.queryByText(/recorded to the Media/)).not.toBeInTheDocument();
    await userEvent.click(await screen.findByRole("button", { name: "Results" }));
    expect(await screen.findByText("added.txt")).toBeInTheDocument();
    expect(screen.getByText("added")).toBeInTheDocument();
    expect(screen.queryByText(/Not checked|Check passed/)).not.toBeInTheDocument();
    expect(screen.queryByRole("tab", { name: "Coverage" })).not.toBeInTheDocument();
    expect(listEntries).toHaveBeenCalledWith(
      { id: 30n, limit: 200, cursor: "", order: JobResultOrder.ASCENDING, includeTotal: true },
      { abort: expect.any(AbortSignal) },
    );
  });
  it("can close a loading results dialog and rejects late results on reopening", async () => {
    let finish!: (value: unknown) => void;
    listEntries.mockReturnValueOnce({
      response: new Promise((resolve) => {
        finish = resolve;
      }),
    });
    render(<ScanCard job={Job.create({ id: 30n, kind: JobKind.SCAN, status: JobStatus.COMPLETED })} />);
    await userEvent.click(screen.getByRole("button", { name: "Results" }));
    expect(screen.getByRole("progressbar", { name: "Loading Job results" })).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Close" }));
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Results" }));
    await screen.findByText("added.txt");
    await act(async () => {
      finish({ entries: [ScanEntry.create({ id: 2n, path: "stale.txt" })], hasMore: true, totalEntryCount: 1n });
    });
    expect(screen.queryByText("stale.txt")).not.toBeInTheDocument();
    expect(screen.getByText("added.txt")).toBeInTheDocument();
  });
  it("shows progress read errors and lets results retry independently", async () => {
    getProgress.mockImplementation(() => ({ response: Promise.reject(new Error("Progress unavailable")) }));
    listEntries.mockImplementationOnce(() => ({ response: Promise.reject(new Error("Results unavailable")) }));
    render(<ScanCard job={Job.create({ id: 30n, kind: JobKind.SCAN, status: JobStatus.COMPLETED })} />);
    expect(await screen.findByText("Progress unavailable")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Results" }));
    expect(await screen.findByText("Results unavailable")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByText("added.txt")).toBeInTheDocument();
    expect(screen.queryByText("Results unavailable")).not.toBeInTheDocument();
  });
  it("shows a per-file Preview generation failure without losing the Scan finding", async () => {
    getProgress.mockReturnValue(call({ progress: Progress.create({ totalKnown: true, totalFileCount: 1n }), addedCount: 1n, previewsFailedCount: 1n }));
    listEntries.mockReturnValue(
      call({
        entries: [
          ScanEntry.create({
            id: 1n,
            path: "image.jpg",
            change: ScanChange.ADDED,
            finding: ScanFinding.NOT_CHECKED,
            preview: ScanPreviewOutcome.FAILED,
            previewError: "Decoder could not open the image",
          }),
        ],
        hasMore: false,
        totalEntryCount: 1n,
      }),
    );
    render(<ScanCard job={Job.create({ id: 30n, kind: JobKind.SCAN, status: JobStatus.COMPLETED })} />);
    expect(await screen.findByText("Previews failed")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Results" }));
    expect(await screen.findByText("image.jpg")).toBeInTheDocument();
    expect(screen.getByText(/Preview failed: Decoder could not open the image/)).toHaveTextContent(/added/);
  });
  it("names the Media a completed Media Scan recorded to and links no Apply action", async () => {
    getProgress.mockReturnValue(call({ progress: Progress.create({ totalKnown: true }), mediaKind: MediaKind.TAPE, mediaId: 4n, mediaIdentity: "ABC001" }));
    render(<ScanCard job={Job.create({ id: 33n, kind: JobKind.SCAN, status: JobStatus.COMPLETED, targetName: "Shelf tape" })} />);
    expect(await screen.findByText("The result was recorded to the Media Shelf tape.")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /Apply/ })).not.toBeInTheDocument();
    expect(screen.queryByText(/pending/)).not.toBeInTheDocument();
  });
  it("falls back to the identity and counts a Volume's pending differences", async () => {
    getProgress.mockReturnValue(
      call({
        progress: Progress.create({ totalKnown: true }),
        mediaKind: MediaKind.VOLUME,
        mediaId: 5n,
        mediaIdentity: "uuid-1",
        changedCount: 3n,
        damagedCount: 1n,
        removedCount: 2n,
      }),
    );
    render(<ScanCard job={Job.create({ id: 33n, kind: JobKind.SCAN, status: JobStatus.COMPLETED })} />);
    expect(await screen.findByText(/recorded to the Media uuid-1\./)).toHaveTextContent(
      /4 copies differ from their records and are pending a decision.*Resolve differences…/,
    );
  });
  it("counts pending differences of a Volume read that stopped early", async () => {
    getProgress.mockReturnValue(
      call({
        progress: Progress.create({ totalKnown: true }),
        incomplete: true,
        mediaKind: MediaKind.VOLUME,
        mediaId: 5n,
        mediaIdentity: "uuid-1",
        removedCount: 1n,
      }),
    );
    render(<ScanCard job={Job.create({ id: 39n, kind: JobKind.SCAN, status: JobStatus.FAILED })} />);
    const notice = await screen.findByText(/The read stopped before reaching every file/);
    expect(notice).toHaveTextContent(/1 copy differs from its record.*Resolve differences…/);
    // A stopped read says once that it did not reach every file.
    expect(notice).not.toHaveTextContent("did not reach");
  });
  it("shows the Media header and parity shards of a Media series member, whose copies are never pending", async () => {
    getProgress.mockReturnValue(
      call({
        progress: Progress.create({ totalKnown: true }),
        mediaKind: MediaKind.VOLUME,
        mediaId: 5n,
        changedCount: 2n,
        removedCount: 1n,
        series: ScanSeriesResult.create({
          mediaHeader: ScanFinding.MISMATCH,
          mediaHeaderDetail: "the series number is 9, not 4",
          healthyParityShardCount: 1n,
          damagedParityShardCount: 1n,
          missingParityShardCount: 1n,
          unreadParityShardCount: 1n,
          unhealthyParityShards: [
            { group: 2n, index: 2, finding: ScanFinding.MISMATCH, detail: "the payload has another SHA-256" },
            { group: 3n, index: 1, finding: ScanFinding.MISSING, detail: "no such file" },
          ],
        }),
      }),
    );
    render(<ScanCard job={Job.create({ id: 42n, kind: JobKind.SCAN, status: JobStatus.COMPLETED, targetName: "Shelf disk" })} />);
    expect(await screen.findByText("Media header · Likely damage · the series number is 9, not 4")).toBeInTheDocument();
    expect(screen.getByText("Parity group 2 · parity shard 2 · Likely damage · the payload has another SHA-256")).toBeInTheDocument();
    expect(screen.getByText("Parity group 3 · parity shard 1 · Missing · no such file")).toBeInTheDocument();
    expect(screen.getByText("Parity shards passed").parentElement).toHaveTextContent("1 of 4");
    expect(screen.queryByText(/pending a decision/)).not.toBeInTheDocument();
  });
  it("shows a healthy Media series member by its rows alone and names series data without a record", async () => {
    getProgress.mockReturnValue(
      call({
        progress: Progress.create({ totalKnown: true }),
        mediaKind: MediaKind.TAPE,
        mediaId: 4n,
        series: ScanSeriesResult.create({ mediaHeader: ScanFinding.MATCH, healthyParityShardCount: 2n }),
      }),
    );
    const page = render(<ScanCard job={Job.create({ id: 43n, kind: JobKind.SCAN, status: JobStatus.COMPLETED, targetName: "Shelf tape" })} />);
    expect((await screen.findByText("Media header")).parentElement).toHaveTextContent("Check passed");
    expect(screen.getByText("Parity shards passed").parentElement).toHaveTextContent("2 of 2");
    expect(screen.getAllByRole("alert")).toHaveLength(1);
    page.unmount();

    getProgress.mockReturnValue(
      call({ progress: Progress.create({ totalKnown: true }), mediaKind: MediaKind.TAPE, mediaId: 4n, series: ScanSeriesResult.create({ unrecorded: true }) }),
    );
    render(<ScanCard job={Job.create({ id: 44n, kind: JobKind.SCAN, status: JobStatus.COMPLETED, targetName: "Shelf tape" })} />);
    expect(await screen.findByText(/carries data of a Media series that the Library does not record/)).toBeInTheDocument();
    expect(screen.queryByText("Media header")).not.toBeInTheDocument();
  });
  it("says nothing was recorded by a failed Media Scan without incomplete", async () => {
    getProgress.mockReturnValue(call({ progress: Progress.create({ totalKnown: true }), mediaKind: MediaKind.TAPE, mediaIdentity: "ABC001" }));
    render(<ScanCard job={Job.create({ id: 33n, kind: JobKind.SCAN, status: JobStatus.FAILED, error: "device error" })} />);
    await screen.findByText("Added");
    expect(screen.queryByText(/recorded to the Media/)).not.toBeInTheDocument();
    expect(screen.queryByText(/read stopped/)).not.toBeInTheDocument();
  });

  it("claims no recording when a stopped read left the medium without a Library record", async () => {
    getProgress.mockReturnValue(
      call({ progress: Progress.create({ totalKnown: true }), incomplete: true, unreadableCount: 1n, mediaKind: MediaKind.TAPE, mediaIdentity: "NEW001" }),
    );
    render(<ScanCard job={Job.create({ id: 40n, kind: JobKind.SCAN, status: JobStatus.FAILED, error: "device error" })} />);
    await screen.findByText("Unreadable");
    expect(screen.queryByText(/recorded to the Media|read stopped/)).not.toBeInTheDocument();
  });

  it("says Not checked only for a Media Scan copy known from its signature cache entry", async () => {
    listEntries.mockReturnValue(
      call({
        entries: [
          // A Location or Library Scan checks no copy, so its rows state only the change.
          ScanEntry.create({ id: 1n, locationId: 2n, path: "same.txt", change: ScanChange.UNCHANGED, finding: ScanFinding.NOT_CHECKED }),
          ScanEntry.create({ id: 2n, locationId: 2n, path: "edited.txt", change: ScanChange.CHANGED, finding: ScanFinding.NOT_CHECKED }),
          ScanEntry.create({ id: 3n, locationId: 2n, path: "deleted.txt", change: ScanChange.REMOVED, finding: ScanFinding.NOT_CHECKED }),
          // A Media Scan's recorded copies: gone, and unchanged or moved by a cache entry the read trusted.
          ScanEntry.create({ id: 4n, path: "gone.bin", change: ScanChange.REMOVED, finding: ScanFinding.NOT_CHECKED, positionId: 8n }),
          ScanEntry.create({ id: 5n, path: "cached.bin", change: ScanChange.UNCHANGED, finding: ScanFinding.NOT_CHECKED, positionId: 9n }),
          ScanEntry.create({ id: 6n, path: "renamed.bin", change: ScanChange.MOVED, finding: ScanFinding.NOT_CHECKED, positionId: 10n }),
        ],
        hasMore: false,
        totalEntryCount: 6n,
      }),
    );
    render(<ScanCard job={Job.create({ id: 41n, kind: JobKind.SCAN, status: JobStatus.COMPLETED })} />);
    await userEvent.click(screen.getByRole("button", { name: "Results" }));
    expect(await screen.findByText("same.txt")).toBeInTheDocument();
    expect(screen.getByText("unchanged")).toBeInTheDocument();
    expect(screen.getByText("changed")).toBeInTheDocument();
    expect(screen.getAllByText("removed")).toHaveLength(2);
    expect(screen.getByText("unchanged · Not checked")).toBeInTheDocument();
    expect(screen.getByText("moved · Not checked")).toBeInTheDocument();
    expect(screen.getAllByText(/Not checked/)).toHaveLength(2);
  });

  it("reports unhealthy observations and each kind of change without implying a repair", async () => {
    getProgress.mockReturnValue(
      call({
        progress: Progress.create({ totalKnown: true }),
        matchedCount: 1n,
        damagedCount: 1n,
        missingCount: 1n,
        unverifiableCount: 1n,
        movedCount: 2n,
      }),
    );
    listEntries.mockReturnValue(
      call({
        entries: [
          ScanEntry.create({ id: 1n, path: "damaged.jpg", change: ScanChange.UNCHANGED, finding: ScanFinding.MISMATCH }),
          ScanEntry.create({ id: 2n, path: "missing.jpg", finding: ScanFinding.MISSING }),
          ScanEntry.create({ id: 3n, path: "moved.jpg", change: ScanChange.MOVED, finding: ScanFinding.MATCH }),
          ScanEntry.create({ id: 4n, path: "touched.jpg", change: ScanChange.UNCHANGED, finding: ScanFinding.MATCH }),
          ScanEntry.create({ id: 5n, path: "other.jpg", finding: ScanFinding.UNVERIFIABLE }),
          ScanEntry.create({ id: 6n, path: "trusted.jpg", change: ScanChange.UNCHANGED, finding: ScanFinding.NOT_CHECKED, positionId: 6n }),
        ],
        hasMore: false,
        totalEntryCount: 6n,
      }),
    );
    render(<ScanCard job={Job.create({ id: 34n, kind: JobKind.SCAN, status: JobStatus.COMPLETED })} />);
    expect(await screen.findByText("Likely damage")).toBeInTheDocument();
    expect(screen.getByText("Content not compared")).toBeInTheDocument();
    expect(screen.getByText("Moved")).toBeInTheDocument();
    expect(screen.queryByText("Content mismatch")).not.toBeInTheDocument();
    expect(screen.queryByText("No baseline")).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Results" }));
    expect(await screen.findByText("damaged.jpg")).toBeInTheDocument();
    expect(screen.getByText("unchanged · Likely damage")).toBeInTheDocument();
    expect(screen.getByText("Missing", { selector: "span" })).toBeInTheDocument();
    expect(screen.getByText("moved")).toBeInTheDocument();
    expect(screen.getByText("unchanged")).toBeInTheDocument();
    expect(screen.getByText("unchanged · Not checked")).toBeInTheDocument();
    expect(screen.getByText("Content not compared", { selector: "p" })).toBeInTheDocument();
  });
  it("tells how many recorded copies a completed Media Scan did not reach and labels the entries it did not read", async () => {
    getProgress.mockReturnValue(
      call({
        progress: Progress.create({ totalKnown: true }),
        incomplete: true,
        unreadCount: 2n,
        unreadableCount: 1n,
        mediaKind: MediaKind.TAPE,
        mediaId: 4n,
        mediaIdentity: "ABC001",
      }),
    );
    listEntries.mockReturnValue(
      call({
        entries: [
          ScanEntry.create({ id: 1n, path: "unreached.bin", change: ScanChange.UNSPECIFIED, finding: ScanFinding.NOT_CHECKED }),
          ScanEntry.create({ id: 2n, path: "failed.bin", change: ScanChange.UNSPECIFIED, finding: ScanFinding.UNREADABLE }),
          ScanEntry.create({ id: 3n, path: "gone.bin", change: ScanChange.UNSPECIFIED, finding: ScanFinding.MISSING }),
        ],
        hasMore: false,
        totalEntryCount: 3n,
      }),
    );
    render(<ScanCard job={Job.create({ id: 35n, kind: JobKind.SCAN, status: JobStatus.COMPLETED })} />);
    expect(
      await screen.findByText("The result was recorded to the Media ABC001. The read did not reach every file; 2 recorded copies keep their records."),
    ).toBeInTheDocument();
    expect(screen.getByText("Unreadable", { selector: "span, p" })).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Results" }));
    await screen.findByText("unreached.bin");
    expect(screen.getAllByText("Not read")).toHaveLength(1);
    expect(screen.getAllByText("Unreadable")).toHaveLength(2);
    expect(screen.getByText("Missing", { selector: "p" })).toBeInTheDocument();
  });
  it("tells that a stopped Media Scan recorded what it read and keeps the unreached copies' records", async () => {
    getProgress.mockReturnValue(
      call({
        progress: Progress.create({ totalKnown: true }),
        incomplete: true,
        unreadCount: 1n,
        mediaKind: MediaKind.TAPE,
        mediaId: 4n,
        mediaIdentity: "ABC001",
      }),
    );
    render(<ScanCard job={Job.create({ id: 37n, kind: JobKind.SCAN, status: JobStatus.FAILED, error: "device error" })} />);
    expect(
      await screen.findByText(
        "The read stopped before reaching every file. What it read was recorded to the Media ABC001. 1 recorded copy it did not reach keeps its record.",
      ),
    ).toBeInTheDocument();
    expect(screen.queryByText(/The result was recorded/)).not.toBeInTheDocument();
  });
  it("tells that a listing which skipped an entry is incomplete even with no recorded copy unread", async () => {
    getProgress.mockReturnValue(
      call({ progress: Progress.create({ totalKnown: true }), incomplete: true, unreadCount: 0n, mediaKind: MediaKind.VOLUME, mediaId: 5n }),
    );
    listEntries.mockReturnValue(
      call({
        entries: [
          ScanEntry.create({
            id: 1n,
            path: "bad-dir",
            change: ScanChange.UNSPECIFIED,
            finding: ScanFinding.NOT_CHECKED,
            detail: "readdir bad-dir: input/output error",
          }),
        ],
        hasMore: false,
        totalEntryCount: 1n,
      }),
    );
    render(<ScanCard job={Job.create({ id: 38n, kind: JobKind.SCAN, status: JobStatus.COMPLETED })} />);
    const notice = await screen.findByText(/The result was recorded to the Media/);
    expect(notice).toHaveTextContent("The read did not reach every file.");
    expect(notice).not.toHaveTextContent(/read stopped|recorded copy|recorded copies/);
    await userEvent.click(screen.getByRole("button", { name: "Results" }));
    expect(await screen.findByText("Not read · readdir bad-dir: input/output error")).toBeInTheDocument();
  });
  it("shows no notice or Not read row when the read reached every file", async () => {
    render(<ScanCard job={Job.create({ id: 36n, kind: JobKind.SCAN, status: JobStatus.COMPLETED })} />);
    await screen.findByText("Added");
    expect(screen.queryByText(/The read did not reach/)).not.toBeInTheDocument();
    expect(screen.queryByText("Not read")).not.toBeInTheDocument();
  });
  it.each([JobPhase.PROCESSING_CONTENT, JobPhase.QUEUED])("uses the common cancellation action for an admitted attempt at phase %s", async (phase) => {
    render(<ScanCard job={Job.create({ id: 31n, kind: JobKind.SCAN, status: JobStatus.PREPARING, phase })} />);
    await userEvent.click(screen.getByRole("button", { name: "Cancel" }));
    expect(cancel).not.toHaveBeenCalled();
    await userEvent.click(screen.getByRole("button", { name: "Stop job" }));
    expect(cancel).toHaveBeenCalledWith({ id: 31n });
  });
});
