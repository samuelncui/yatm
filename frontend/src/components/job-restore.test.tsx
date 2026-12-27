import type { ReactNode } from "react";

import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";

import {
  CopyStatus,
  Job,
  JobKind,
  JobPhase,
  JobResultOrder,
  JobStatus,
  Media,
  MediaKind,
  Progress,
  RestoreCandidate,
  RestoreItem,
  RestoreMedia,
  RestoreSource,
} from "@/entity";

const { deviceList, mediaInspect, mediaListAPI, restoreMedia, getProgress, getCreation, listMedia, listFiles } = vi.hoisted(() => ({
  getCreation: vi.fn(),
  deviceList: vi.fn(),
  mediaInspect: vi.fn(),
  mediaListAPI: vi.fn(),
  restoreMedia: vi.fn(),
  getProgress: vi.fn(),
  listMedia: vi.fn(),
  listFiles: vi.fn(),
}));

vi.mock("@/api", () => ({
  mediaCli: { listDevices: deviceList, inspect: mediaInspect, list: mediaListAPI },
  restoreJobCli: { restoreMedia, getProgress, getCreation, listMedia, listFiles },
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

import { RestoreCard } from "@/components/job-restore";
import { tapeProfile } from "@/test/media-profile";

const call = <T,>(response: T) => ({ response: Promise.resolve(response) });

beforeEach(() => {
  deviceList.mockReset();
  mediaInspect.mockReset();
  mediaListAPI.mockReset();
  restoreMedia.mockReset();
  getProgress.mockReset();
  listMedia.mockReset();
  listFiles.mockReset();
  deviceList.mockReturnValue(call({ devices: [{ device: "/dev/nst0", busy: false, detail: "", kind: 1 }] }));
  mediaListAPI.mockReturnValue(call({ media: [] }));
  restoreMedia.mockReturnValue(call({}));
  getCreation.mockReset().mockReturnValue(call({ unavailableReason: "" }));
});

describe("RestoreCard", () => {
  it.each([JobPhase.COPYING_FROM_MEDIA, JobPhase.QUEUED])(
    "offers Cancel instead of another Media choice during an admitted Restore at phase %s",
    async (phase) => {
      getProgress.mockReturnValue(call({ progress: Progress.create({ totalKnown: true, totalFileCount: 1n, stage: { phase } }) }));
      listMedia.mockReturnValue(call({ media: [RestoreMedia.create({ mediaId: 9n, identity: "TST875", status: CopyStatus.PENDING })], hasMore: false }));
      render(<RestoreCard job={Job.create({ id: 20n, kind: JobKind.RESTORE, status: JobStatus.READY, phase })} />);

      await screen.findByText("TST875: pending");
      expect(screen.getByRole("button", { name: "Cancel" })).toBeEnabled();
      expect(screen.queryByRole("button", { name: "Choose archive storage to read" })).not.toBeInTheDocument();
      expect(screen.queryByRole("button", { name: "Delete" })).not.toBeInTheDocument();
    },
  );

  it("reads every Restore Media page by the last Media's cursor", async () => {
    getProgress.mockReturnValue(call({ progress: Progress.create({ totalKnown: true, totalFileCount: 2n, stage: { phase: JobPhase.UNSPECIFIED } }) }));
    listMedia
      .mockReturnValueOnce(call({ media: [RestoreMedia.create({ mediaId: 9n, identity: "TST875", status: CopyStatus.PENDING })], hasMore: true }))
      .mockReturnValueOnce(call({ media: [RestoreMedia.create({ mediaId: 12n, identity: "TST876", status: CopyStatus.PENDING })], hasMore: false }));
    render(<RestoreCard job={Job.create({ id: 20n, kind: JobKind.RESTORE, status: JobStatus.READY })} />);

    await screen.findByText("TST876: pending");
    expect(listMedia).toHaveBeenNthCalledWith(1, expect.objectContaining({ cursor: "" }), expect.anything());
    expect(listMedia).toHaveBeenNthCalledWith(2, expect.objectContaining({ cursor: "9" }), expect.anything());
  });

  it("reads the Media list again only when the pending files or the phase change, or polling starts over", async () => {
    vi.useFakeTimers();
    const reply = (pendingFiles: bigint, phase: JobPhase) =>
      call({ progress: Progress.create({ totalFileCount: 2n, stage: { phase } }), summary: { pendingFiles } });
    getProgress.mockReturnValue(reply(2n, JobPhase.COPYING_FROM_MEDIA));
    listMedia.mockReturnValue(call({ media: [RestoreMedia.create({ mediaId: 9n, identity: "TST875", status: CopyStatus.PENDING })], hasMore: false }));
    const job = (phase: JobPhase) => Job.create({ id: 20n, kind: JobKind.RESTORE, status: JobStatus.READY, phase });
    const view = render(<RestoreCard job={job(JobPhase.COPYING_FROM_MEDIA)} />);
    const poll = () => act(() => vi.advanceTimersByTimeAsync(2000));
    await act(() => vi.advanceTimersByTimeAsync(0));
    await poll();
    await poll();
    expect(getProgress).toHaveBeenCalledTimes(3);
    expect(listMedia).toHaveBeenCalledOnce();
    expect(mediaListAPI).toHaveBeenCalledOnce();
    expect(screen.getByText("TST875: pending")).toBeInTheDocument();

    getProgress.mockReturnValue(reply(1n, JobPhase.COPYING_FROM_MEDIA));
    await poll();
    await poll();
    expect(listMedia).toHaveBeenCalledTimes(2);

    // Parts of rebuilds that the Media gave finish no file, and show when the reading ends.
    getProgress.mockReturnValue(reply(1n, JobPhase.FINALIZING_MEDIA));
    listMedia.mockReturnValue(call({ media: [RestoreMedia.create({ mediaId: 9n, identity: "TST875", status: CopyStatus.COMPLETED })], hasMore: false }));
    await poll();
    await poll();
    expect(listMedia).toHaveBeenCalledTimes(3);
    expect(screen.getByText("TST875")).toBeInTheDocument();

    // A Job that stopped running reads once more, whatever the numbers are.
    view.rerender(<RestoreCard job={job(JobPhase.UNSPECIFIED)} />);
    await act(() => vi.advanceTimersByTimeAsync(0));
    expect(listMedia).toHaveBeenCalledTimes(4);
    view.unmount();
    vi.useRealTimers();
  });

  it("asks for the Media list again after it failed", async () => {
    vi.useFakeTimers();
    getProgress.mockReturnValue(call({ progress: Progress.create({ totalFileCount: 1n }), summary: { pendingFiles: 1n } }));
    listMedia
      .mockReturnValueOnce({ response: Promise.reject(new Error("busy")) })
      .mockReturnValue(call({ media: [RestoreMedia.create({ mediaId: 9n, identity: "TST875", status: CopyStatus.PENDING })], hasMore: false }));
    const view = render(<RestoreCard job={Job.create({ id: 20n, kind: JobKind.RESTORE, status: JobStatus.READY })} />);
    await act(() => vi.advanceTimersByTimeAsync(2000));
    expect(listMedia).toHaveBeenCalledTimes(2);
    expect(screen.getByText("TST875: pending")).toBeInTheDocument();
    view.unmount();
    vi.useRealTimers();
  });

  it("names the Media a rebuild needs and where each file came from", async () => {
    getProgress.mockReturnValue(call({ progress: Progress.create({ totalFileCount: 3n }), summary: { verifiedFiles: 1n, failedFiles: 1n, pendingFiles: 1n } }));
    listMedia.mockReturnValue(
      call({
        media: [
          RestoreMedia.create({ mediaId: 9n, identity: "TST875", fileCount: 5n, rebuildFileCount: 2n, status: CopyStatus.PENDING }),
          RestoreMedia.create({ mediaId: 10n, identity: "TST876", fileCount: 1n, rebuildFileCount: 1n, status: CopyStatus.COMPLETED }),
        ],
        hasMore: false,
      }),
    );
    const candidate = (mediaId: bigint, mediaPath: string) => RestoreCandidate.create({ mediaId, mediaPath });
    listFiles.mockReturnValue(
      call({
        items: [
          RestoreItem.create({ id: 1n, status: CopyStatus.COMPLETED, source: RestoreSource.SCRATCH, linked: true, candidate: candidate(0n, "raw.txt") }),
          RestoreItem.create({
            id: 2n,
            status: CopyStatus.COMPLETED,
            source: RestoreSource.SERIES,
            failed: true,
            resultMessage: "no usable copy",
            candidate: candidate(0n, "lost.txt"),
          }),
          RestoreItem.create({ id: 3n, status: CopyStatus.PENDING, source: RestoreSource.SERIES, candidate: candidate(9n, "rebuilt.txt") }),
        ],
        hasMore: false,
        totalFileCount: 3n,
      }),
    );
    render(<RestoreCard job={Job.create({ id: 20n, kind: JobKind.RESTORE, status: JobStatus.READY })} />);

    expect(await screen.findByText("TST875: pending, rebuilds 2 files")).toBeInTheDocument();
    expect(screen.getByText("TST876")).toBeInTheDocument();
    expect(screen.getByText("1 not restored")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Restore without Media" })).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Results" }));
    expect(await screen.findByText(/Verified · Linked · From the scratch directory/)).toBeInTheDocument();
    expect(screen.getByText(/Not restored · no usable copy/)).toBeInTheDocument();
    expect(screen.getByText(/pending · Rebuilt from its Media series/)).toBeInTheDocument();
  });

  it("names the folder the Job restores to", async () => {
    getProgress.mockReturnValue(call({ progress: Progress.create({ totalFileCount: 1n }), summary: { pendingFiles: 0n } }));
    listMedia.mockReturnValue(call({ media: [], hasMore: false }));
    getCreation.mockReturnValue(
      call({ request: { spec: { destination: { locationId: 7n, rootPath: "/srv/restore", path: "2026/trip" } } }, unavailableReason: "" }),
    );
    render(<RestoreCard job={Job.create({ id: 20n, kind: JobKind.RESTORE, status: JobStatus.COMPLETED })} />);

    expect(await screen.findByText("Restore to /srv/restore/2026/trip")).toBeVisible();
    expect(getCreation).toHaveBeenCalledExactlyOnceWith({ id: 20n, latest: false }, expect.anything());
  });

  it("restores without Media the pending files that no Media is needed for", async () => {
    getProgress.mockReturnValue(call({ progress: Progress.create({ totalFileCount: 1n }), summary: { pendingFiles: 1n } }));
    listMedia.mockReturnValue(call({ media: [], hasMore: false }));
    render(<RestoreCard job={Job.create({ id: 20n, kind: JobKind.RESTORE, status: JobStatus.READY })} />);

    await userEvent.click(await screen.findByRole("button", { name: "Restore without Media" }));
    expect(restoreMedia).toHaveBeenCalledWith({ id: 20n, withoutMedia: true });
    expect(screen.queryByRole("button", { name: "Choose archive storage to read" })).not.toBeInTheDocument();
  });

  it("offers Media after a Restore Media failure returns to idle READY with its error", async () => {
    getProgress.mockReturnValue(call({ progress: Progress.create({ totalKnown: true, totalFileCount: 1n, stage: { phase: JobPhase.UNSPECIFIED } }) }));
    listMedia.mockReturnValue(call({ media: [RestoreMedia.create({ mediaId: 9n, identity: "TST875", status: CopyStatus.PENDING })], hasMore: false }));
    render(<RestoreCard job={Job.create({ id: 20n, kind: JobKind.RESTORE, status: JobStatus.READY, error: "Media unavailable" })} />);

    expect(await screen.findByRole("button", { name: "Choose archive storage to read" })).toBeEnabled();
    expect(screen.getByRole("alert")).toHaveTextContent("Media unavailable");
  });

  it("does not offer Media for a terminal FAILED Restore even when manifest totals are known", async () => {
    getProgress.mockReturnValue(
      call({ progress: Progress.create({ totalKnown: true, totalFileCount: 1n, stage: { phase: JobPhase.UNSPECIFIED } }), summary: { pendingFiles: 1n } }),
    );
    listMedia.mockReturnValue(call({ media: [], hasMore: false }));
    render(<RestoreCard job={Job.create({ id: 20n, kind: JobKind.RESTORE, status: JobStatus.FAILED })} />);

    await screen.findByText("1 pending");
    expect(screen.queryByRole("button", { name: "Choose archive storage to read" })).not.toBeInTheDocument();
  });

  it("loads bounded restore results through the shared dialog", async () => {
    const media = RestoreMedia.create({ mediaId: 9n, identity: "TST875", fileCount: 1n, status: CopyStatus.PENDING });
    getProgress.mockReturnValue(call({ progress: Progress.create({ totalFileCount: 1n, totalBytes: 10n }) }));
    listMedia.mockReturnValue(call({ media: [media], hasMore: false }));
    listFiles.mockReturnValue(
      call({
        items: [
          RestoreItem.create({
            id: 4n,
            sizeBytes: 10n,
            status: CopyStatus.PENDING,
            candidate: RestoreCandidate.create({ mediaId: 9n, mediaPath: "saved/file.txt" }),
          }),
        ],
        hasMore: false,
        totalFileCount: 1n,
      }),
    );
    const value = Job.create({
      id: 20n,
      kind: JobKind.RESTORE,
      status: JobStatus.READY,
      phase: JobPhase.UNSPECIFIED,
    });

    render(<RestoreCard job={value} />);
    expect(await screen.findByText("TST875: pending")).toBeInTheDocument();

    await userEvent.click(screen.getByRole("button", { name: "Results" }));
    expect(await screen.findByText("saved/file.txt")).toBeInTheDocument();
    // One composite sequence spans every Media, so the view needs no Media argument.
    expect(listFiles).toHaveBeenCalledWith(
      { id: 20n, limit: 200, cursor: "", order: JobResultOrder.ASCENDING, includeTotal: true, filterStatus: [] },
      { abort: expect.any(AbortSignal) },
    );

    await userEvent.click(screen.getByRole("button", { name: "Close" }));
    expect(screen.queryByRole("dialog", { name: "Restore results" })).not.toBeInTheDocument();
  });

  it("waits for known Restore candidates before allowing the Media chooser", async () => {
    const pending = RestoreMedia.create({ mediaId: 9n, identity: "TST875", fileCount: 1n, status: CopyStatus.PENDING });
    const tape = Media.create({
      id: 9n,
      kind: MediaKind.TAPE,
      identity: "TST875",
      name: "Required Tape",
      profile: { kind: { oneofKind: "tape", tape: tapeProfile("ltfs_v1") } },
    });
    let finish!: (value: { media: RestoreMedia[]; hasMore: boolean }) => void;
    getProgress.mockReturnValue(call({ progress: Progress.create({ totalFileCount: 1n, totalBytes: 10n }) }));
    listMedia.mockReturnValue({ response: new Promise((resolve) => (finish = resolve)) });
    mediaListAPI.mockReturnValue(call({ media: [tape] }));
    mediaInspect.mockReturnValue(call({ identity: "TST875", media: tape, fileCount: 1n }));
    render(<RestoreCard job={Job.create({ id: 20n, kind: JobKind.RESTORE, status: JobStatus.READY })} />);
    await waitFor(() => expect(listMedia).toHaveBeenCalledOnce());
    expect(screen.queryByRole("button", { name: "Choose archive storage to read" })).not.toBeInTheDocument();
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    expect(screen.queryByText("This Job has no pending Media.")).not.toBeInTheDocument();
    expect(mediaListAPI).not.toHaveBeenCalled();
    await act(async () => finish({ media: [pending], hasMore: false }));
    const chooser = await screen.findByRole("button", { name: "Choose archive storage to read" });
    expect(chooser).toBeEnabled();
    await userEvent.click(chooser);
    const submit = await screen.findByRole("button", { name: "Start restore" });
    await waitFor(() => expect(submit).toBeEnabled());
    await userEvent.click(submit);
    expect(mediaInspect).toHaveBeenCalledOnce();
    expect(restoreMedia).toHaveBeenCalledWith({
      id: 20n,
      withoutMedia: false,
      target: expect.objectContaining({ kind: MediaKind.TAPE, device: "/dev/nst0", expectedMediaId: 0n, expectedIdentity: "" }),
    });
  });

  it("submits only after the inserted Tape matches a pending Media", async () => {
    const pending = RestoreMedia.create({ mediaId: 9n, identity: "TST875", fileCount: 1n, status: CopyStatus.PENDING });
    const tape = Media.create({
      id: 9n,
      kind: MediaKind.TAPE,
      identity: "TST875",
      name: "Required Tape",
      profile: { kind: { oneofKind: "tape", tape: tapeProfile("ltfs_v1") } },
    });
    getProgress.mockReturnValue(call({ progress: Progress.create({ totalFileCount: 1n, totalBytes: 10n }) }));
    listMedia.mockReturnValue(call({ media: [pending], hasMore: false }));
    mediaListAPI.mockReturnValue(call({ media: [tape] }));
    mediaInspect.mockReturnValue(call({ identity: "TST875", media: tape, fileCount: 1n }));
    const value = Job.create({
      id: 20n,
      kind: JobKind.RESTORE,
      status: JobStatus.READY,
      phase: JobPhase.UNSPECIFIED,
    });

    render(<RestoreCard job={value} />);
    await screen.findByText("Required Tape: pending");
    await userEvent.click(screen.getByRole("button", { name: "Choose archive storage to read" }));
    await screen.findByRole("combobox", { name: "Tape device" });
    expect(screen.queryByRole("combobox", { name: "Storage type" })).not.toBeInTheDocument();
    const submit = await screen.findByRole("button", { name: "Start restore" });
    await waitFor(() => expect(submit).toBeEnabled());
    await userEvent.click(submit);

    expect(mediaInspect).toHaveBeenCalledWith({
      kind: MediaKind.TAPE,
      device: "/dev/nst0",
      identity: undefined,
    });
    expect(restoreMedia).toHaveBeenCalledWith({
      id: 20n,
      withoutMedia: false,
      target: expect.objectContaining({ kind: MediaKind.TAPE, device: "/dev/nst0", expectedMediaId: 0n, expectedIdentity: "" }),
    });
  });
});
