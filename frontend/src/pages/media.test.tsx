import { act, renderHook, screen, waitFor, within } from "@testing-library/react";
import { render } from "@/state/test-render";
import { MemoryRouter, useLocation } from "react-router";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { ChonkyActions, type ChonkyFileActionData, type FileData } from "@samuelncui/chonky";

import { DeleteMediaAction, RenameMediaAction, InspectMediaAction, LoadMoreAction, ScanMediaAction, ImportPositionsAction, TrimLibraryAction } from "@/actions";
import { DeviceKind, DeviceState, Media, MediaAccess, MediaKind, Position } from "@/entity";
import { AppStateProvider } from "@/state/react";

const {
  deviceList,
  mediaGetPositions,
  mediaInspect,
  mediaList,
  mediaDelete,
  mediaRename,
  inspectSeries,
  libraryTrim,
  importPositions,
  createScan,
  toastInfo,
  toastError,
  toastSuccess,
} = vi.hoisted(() => ({
  deviceList: vi.fn(),
  mediaGetPositions: vi.fn(),
  mediaInspect: vi.fn(),
  mediaList: vi.fn(),
  mediaDelete: vi.fn(),
  mediaRename: vi.fn(),
  inspectSeries: vi.fn(),
  libraryTrim: vi.fn(),
  importPositions: vi.fn(),
  createScan: vi.fn(),
  toastInfo: vi.fn(),
  toastError: vi.fn(),
  toastSuccess: vi.fn(),
}));

vi.mock("@/api", async (original) => ({
  ...(await original<typeof import("@/api")>()),
  mediaCli: {
    listDevices: deviceList,
    listPositions: mediaGetPositions,
    inspect: mediaInspect,
    list: mediaList,
    delete: mediaDelete,
    rename: mediaRename,
    inspectSeries,
  },
  cli: { trim: libraryTrim },
  filesCli: { importPositions },
  scanJobCli: { create: createScan },
  convertMedia: (values: Media[]) =>
    values.map((value) => ({
      id: String(value.id),
      name: value.name,
      isDir: true,
      isMedia: true,
      media: Media.create({
        id: value.id,
        name: value.name,
        kind: MediaKind.VOLUME,
        identity: `identity-${value.id}`,
        capabilities: { read: MediaAccess.CONCURRENT_RANDOM, write: MediaAccess.CONCURRENT_RANDOM },
        seriesId: value.seriesId,
        seriesNumber: value.seriesNumber,
        writeState: value.writeState,
        lost: value.lost,
      }),
    })),
  convertPositions: (values: Array<{ id?: bigint; fileId: bigint; mediaId: bigint; path: string }>) =>
    values.map((value) => {
      const isDir = value.path.endsWith("/");
      const detailsAvailable = value.fileId !== 0n;
      return {
        id: `${value.mediaId}:${value.path}`,
        name: value.path,
        isDir,
        openable: isDir || detailsAvailable,
        libraryFileId: detailsAvailable ? String(value.fileId) : undefined,
        detailsAvailable,
        position: Position.create({ id: value.id ?? value.fileId, mediaId: value.mediaId, path: value.path }),
      };
    }),
}));

vi.mock("react-toastify", () => ({ toast: { info: toastInfo, error: toastError, success: toastSuccess, dismiss: vi.fn() } }));
vi.mock("@samuelncui/chonky", async (original) => {
  const actual = await original<typeof import("@samuelncui/chonky")>();
  return {
    ...actual,
    FileBrowser: ({ files, fileActions, onFileAction, clearSelectionOnOutsideClick, children }: any) => (
      <div data-testid="media-chonky-browser" data-clear-selection-on-outside-click={String(clearSelectionOnOutsideClick)}>
        <button onClick={() => onFileAction({ id: "change_selection", state: { selectedFiles: files.slice(0, 1) } })}>Select first row</button>
        {fileActions.map((action: any) => (
          <button key={action.id} onClick={() => onFileAction({ id: action.id, state: { selectedFiles: files, selectedFilesForAction: files } })}>
            {action.button?.name}
          </button>
        ))}
        {children}
      </div>
    ),
    FileContextMenu: () => null,
    FileNavbar: () => null,
    FileToolbar: () => null,
    FileList: ({ loading, loadingLabel, emptyPlaceholder }: any) => (
      <>
        {loading && <div role="status">{loadingLabel}</div>}
        {emptyPlaceholder}
      </>
    ),
  };
});

import { InspectMediaDialog, MediaBrowser, useMediaBrowser } from "@/pages/media";
import { tapeProfile } from "@/test/media-profile";
import { seriesMember, seriesReply } from "@/test/media-series";

const call = <T,>(response: T) => ({ response: Promise.resolve(response) });
const inventoryEntry = {
  id: "7",
  name: "Archive",
  isMedia: true,
  position: { id: 7n, signature: new Uint8Array([1]) },
  media: Media.create({
    id: 7n,
    kind: MediaKind.TAPE,
    encryptionKeySaved: true,
    profile: { kind: { oneofKind: "tape", tape: tapeProfile("ltfs_v1") } },
  }),
};
/** Requests one Media browser action for the selected inventory entry and shows the dialog it raises. */
const ActionHarness = ({ operation }: { operation: { id: string } }) => {
  const browser = useMediaBrowser(
    () => {},
    () => {},
    () => {},
  );
  return (
    <>
      <button
        onClick={() =>
          browser.browserProps.onFileAction({
            id: operation.id,
            state: { selectedFiles: [inventoryEntry], selectedFilesForAction: [inventoryEntry] },
          } as any)
        }
      >
        Request
      </button>
      <button
        onClick={() => browser.browserProps.onFileAction({ id: ChonkyActions.OpenFiles.id, payload: { targetFile: browser.browserProps.files[0] } } as any)}
      >
        Open first Media
      </button>
      {browser.dialog}
    </>
  );
};
const action = (id: string, targetFile?: FileData, selectedFiles: FileData[] = []) =>
  ({
    id,
    payload: { targetFile, files: targetFile ? [targetFile] : [] },
    state: { selectedFiles },
  }) as unknown as ChonkyFileActionData;

beforeEach(() => {
  vi.clearAllMocks();
  deviceList.mockReset();
  mediaGetPositions.mockReset().mockReturnValue(call({ positions: [], hasMore: false }));
  mediaInspect.mockReset();
  mediaList.mockReset();
  deviceList.mockReturnValue(call({ devices: [{ device: "/dev/nst0", busy: false, detail: "", kind: 1 }] }));
  mediaInspect.mockReturnValue(call({ identity: "" }));
  mediaDelete.mockReturnValue(call({}));
  mediaRename.mockReturnValue(call({ media: Media.create({ id: 7n, name: "EXAMPLEDISK14T SN0A1B2C" }) }));
  libraryTrim.mockReturnValue(call({}));
  importPositions.mockReturnValue(call({ fileCount: 1n, directoryCount: 0n, skippedFileCount: 0n, mergedCount: 0n }));
  createScan.mockReturnValue(call({ job: { id: 20n } }));
});

describe("Media series members", () => {
  /** The hook with its rows' details listed and a removal of the given rows. */
  const Harness = ({ selected = [] }: { selected?: FileData[] }) => {
    const browser = useMediaBrowser(
      () => {},
      () => {},
      () => {},
    );
    return (
      <>
        <button onClick={() => browser.browserProps.onFileAction({ id: DeleteMediaAction.id, state: { selectedFilesForAction: selected } } as any)}>
          Request
        </button>
        <ul aria-label="Listed Media">
          {(browser.browserProps.files as (FileData | null)[]).map((file) => (
            <li key={file?.id}>{[file?.name, ...((file?.details as string[]) ?? [])].join(" | ")}</li>
          ))}
        </ul>
        {browser.dialog}
      </>
    );
  };
  const listed = async () => within(await screen.findByRole("list", { name: "Listed Media" }));
  const row = (media: Media) => ({ id: String(media.id), name: media.name, isMedia: true as const, media }) as unknown as FileData;
  const plain = Media.create({ id: 30n, name: "Plain disk", kind: MediaKind.VOLUME });

  it("adds each member's series, number, state and parity to its row with one read per series", async () => {
    mediaList.mockReturnValue(call({ media: [plain, seriesMember(2, { lost: true }).media, seriesMember(1).media], hasMore: false }));
    // The second member holds one parity shard that failed its check; the first holds none.
    inspectSeries.mockReturnValue(call(seriesReply({ members: [seriesMember(1, {}, 2), seriesMember(2, {}, 1, 1)] })));
    render(<Harness />);
    expect(
      await (
        await listed()
      ).findByText("Photos tape 2 | Photos 2026 · series number 2 · Sealed · Lost · parity on Media 1/2 · 1 damaged, missing or unreadable parity shard"),
    ).toBeInTheDocument();
    expect((await listed()).getByText("Photos tape 1 | Photos 2026 · series number 1 · Sealed · parity on Media 2/2")).toBeInTheDocument();
    expect((await listed()).getByText("Plain disk")).toBeInTheDocument();
    expect(inspectSeries).toHaveBeenCalledExactlyOnceWith({ id: 5n });
  });

  it("keeps the facts of the list when the series cannot be read", async () => {
    mediaList.mockReturnValue(call({ media: [seriesMember(1).media], hasMore: false }));
    inspectSeries.mockImplementation(() => ({ response: Promise.reject(new Error("offline")) }));
    render(<Harness />);
    expect(await (await listed()).findByText("Photos tape 1 | Media series member · series number 1 · Sealed")).toBeInTheDocument();
  });

  const removal = async (selected: Media[], lostMediaCount: bigint) => {
    mediaList.mockReturnValue(call({ media: [], hasMore: false }));
    mediaDelete.mockReturnValue(call({ mediaCount: BigInt(selected.length) - lostMediaCount, positionCount: 0n, lostMediaCount }));
    render(<Harness selected={selected.map(row)} />);
    await userEvent.click(screen.getByRole("button", { name: "Request" }));
    return screen.findByRole("dialog", { name: "Remove Media from Library?" });
  };
  const keptLost = /belongs to a Media series whose other members stay\. It is kept and marked lost, together with its copies and parity shards\./;
  const wholeSeries = /^Every member of a Media series is selected\./;
  const removed = /^Archive files are kept\. Their inventory records/;

  it("warns that some members of a series are kept as lost", async () => {
    const dialog = await removal([seriesMember(1).media!], 1n);
    expect(mediaDelete).toHaveBeenCalledExactlyOnceWith({ ids: [11n], dryrun: true });
    expect(within(dialog).getByText(keptLost)).toBeVisible();
    expect(within(dialog).queryByText(wholeSeries)).not.toBeInTheDocument();
    expect(within(dialog).queryByText(removed)).not.toBeInTheDocument();
    await userEvent.click(within(dialog).getByRole("button", { name: "Remove" }));
    await waitFor(() => expect(mediaDelete).toHaveBeenLastCalledWith({ ids: [11n], dryrun: false }));
  });

  it("says that selecting every member removes them", async () => {
    const dialog = await removal([seriesMember(1).media!, seriesMember(2).media!], 0n);
    expect(within(dialog).getByText(wholeSeries)).toBeVisible();
    expect(within(dialog).getByText(removed)).toBeVisible();
    expect(within(dialog).queryByText(keptLost)).not.toBeInTheDocument();
  });

  it("asks at once for Media outside a series", async () => {
    const dialog = await removal([plain], 0n);
    expect(mediaDelete).not.toHaveBeenCalled();
    expect(within(dialog).queryByText(/Media series/)).not.toBeInTheDocument();
    expect(within(dialog).getByText(removed)).toBeVisible();
  });
});

describe("Media page", () => {
  it("reads every page of a Media or Position listing and offers built-in Sort only once it is complete", async () => {
    let finishMedia!: (value: unknown) => void;
    mediaList
      .mockReturnValueOnce(call({ media: [{ id: 1n, name: "First" }], hasMore: true }))
      .mockReturnValueOnce({ response: new Promise((resolve) => (finishMedia = resolve)) });
    mediaGetPositions
      .mockReturnValueOnce(call({ positions: [{ fileId: 10n, mediaId: 1n, path: "a/" }], hasMore: true }))
      .mockReturnValueOnce(call({ positions: [{ fileId: 11n, mediaId: 1n, path: "b/" }], hasMore: false }));
    const { result } = renderHook(
      () =>
        useMediaBrowser(
          () => {},
          () => {},
          () => {},
        ),
      { wrapper: AppStateProvider },
    );
    const sortIds = [ChonkyActions.SortFilesByName.id, ChonkyActions.SortFilesBySize.id, ChonkyActions.SortFilesByDate.id];
    const rootOptions = [ChonkyActions.ToggleHiddenFiles.id, ChonkyActions.ToggleShowFoldersFirst.id];

    // The first page is visible while the next one is read; sorting waits for the complete listing.
    await waitFor(() => expect(result.current.browserProps.files[0]?.name).toBe("First"));
    expect(result.current.browserProps.disableDefaultFileActions).toEqual([...rootOptions, ...sortIds, ChonkyActions.SelectAllFiles.id]);
    expect(result.current.browserProps.fileActions.map((value) => value.id)).not.toContain(LoadMoreAction.id);
    await act(async () => finishMedia({ media: [{ id: 2n, name: "Second" }], hasMore: false }));
    await waitFor(() => expect(result.current.browserProps.files).toHaveLength(2));
    expect(result.current.browserProps.disableDefaultFileActions).toEqual(rootOptions);
    expect(mediaList).toHaveBeenCalledTimes(2);

    act(() => result.current.browserProps.onFileAction(action(ChonkyActions.OpenFiles.id, result.current.browserProps.files[0]!)));
    await waitFor(() => expect(result.current.browserProps.files).toHaveLength(2));
    expect(result.current.browserProps.files.map((file) => file?.name)).toEqual(["a/", "b/"]);
    expect(result.current.browserProps.disableDefaultFileActions).toEqual([ChonkyActions.ToggleHiddenFiles.id]);
  });

  it("keeps a Media selected while expanding Inspector technical details", async () => {
    mediaList.mockReturnValue(call({ media: [{ id: 7n, name: "Archive" }], hasMore: false }));
    render(
      <MemoryRouter>
        <MediaBrowser />
      </MemoryRouter>,
    );

    await waitFor(() => expect(mediaList).toHaveBeenCalled());
    expect(screen.getByTestId("media-chonky-browser")).toHaveAttribute("data-clear-selection-on-outside-click", "false");
    await userEvent.click(screen.getByRole("button", { name: "Select first row" }));
    expect(screen.getByTitle("Archive")).toBeInTheDocument();

    await userEvent.click(screen.getByText("Technical details"));
    expect(screen.getByText("Technical details").closest("details")).toHaveAttribute("open");
    expect(screen.getByTitle("Archive")).toBeInTheDocument();
  });

  it("renames one selected Media through the name prompt and shows the new name", async () => {
    const selectFile = vi.fn();
    const Harness = ({ selected }: { selected: FileData[] }) => {
      const browser = useMediaBrowser(
        () => {},
        () => {},
        selectFile,
      );
      return (
        <>
          <button
            onClick={() =>
              browser.browserProps.onFileAction({ id: RenameMediaAction.id, state: { selectedFiles: selected, selectedFilesForAction: selected } } as any)
            }
          >
            Request
          </button>
          <ul aria-label="Listed Media">
            {(browser.browserProps.files as (FileData | null)[]).map((file) => (
              <li key={file?.id}>{file?.name}</li>
            ))}
          </ul>
          {browser.dialog}
        </>
      );
    };
    mediaList.mockReturnValue(call({ media: [Media.create({ id: 7n, name: "3b58e79e", kind: MediaKind.VOLUME })], hasMore: false }));
    const row = { id: "7", name: "3b58e79e", isMedia: true as const, media: Media.create({ id: 7n, name: "3b58e79e", kind: MediaKind.VOLUME }) };

    // Only a single Media row offers the action.
    expect(RenameMediaAction.fileFilter?.(row)).toBe(true);
    expect(RenameMediaAction.fileFilter?.({ id: "1:file", name: "file" })).toBe(false);
    expect(RenameMediaAction.customVisibility?.({ selectedFilesForAction: [row, row] } as any)).toBe(0);
    expect(RenameMediaAction.customVisibility?.({ selectedFilesForAction: [row] } as any)).toBe(2);

    // The prompt starts from the current name and renames only after confirmation.
    render(<Harness selected={[row]} />);
    expect(await within(screen.getByRole("list", { name: "Listed Media" })).findByText("3b58e79e")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Request" }));
    const dialog = screen.getByRole("dialog", { name: "Rename Media" });
    const input = within(dialog).getByRole("textbox", { name: "Name" });
    expect(input).toHaveValue("3b58e79e");
    expect(mediaRename).not.toHaveBeenCalled();
    await userEvent.clear(input);
    await userEvent.type(input, "EXAMPLEDISK14T SN0A1B2C");
    await userEvent.click(within(dialog).getByRole("button", { name: "Rename" }));
    await waitFor(() => expect(mediaRename).toHaveBeenCalledWith({ id: 7n, name: "EXAMPLEDISK14T SN0A1B2C" }));
    await waitFor(() => expect(selectFile).toHaveBeenCalledWith(expect.objectContaining({ id: "7", name: "EXAMPLEDISK14T SN0A1B2C" })));
    // The listed row is replaced by the renamed Media.
    const listed = within(screen.getByRole("list", { name: "Listed Media" }));
    expect(listed.getByText("EXAMPLEDISK14T SN0A1B2C")).toBeInTheDocument();
    expect(listed.queryByText("3b58e79e")).not.toBeInTheDocument();
  });

  it("keeps the rename prompt open with the error when renaming fails", async () => {
    const selectFile = vi.fn();
    const Harness = ({ selected }: { selected: FileData[] }) => {
      const browser = useMediaBrowser(
        () => {},
        () => {},
        selectFile,
      );
      return (
        <>
          <button
            onClick={() =>
              browser.browserProps.onFileAction({ id: RenameMediaAction.id, state: { selectedFiles: selected, selectedFilesForAction: selected } } as any)
            }
          >
            Request
          </button>
          <ul aria-label="Listed Media">
            {(browser.browserProps.files as (FileData | null)[]).map((file) => (
              <li key={file?.id}>{file?.name}</li>
            ))}
          </ul>
          {browser.dialog}
        </>
      );
    };
    mediaList.mockReturnValue(call({ media: [Media.create({ id: 7n, name: "3b58e79e", kind: MediaKind.VOLUME })], hasMore: false }));
    mediaRename.mockImplementation(() => ({ response: Promise.reject(new Error("name already used")) }));
    const row = { id: "7", name: "3b58e79e", isMedia: true as const, media: Media.create({ id: 7n, name: "3b58e79e", kind: MediaKind.VOLUME }) };
    render(<Harness selected={[row]} />);
    await within(screen.getByRole("list", { name: "Listed Media" })).findByText("3b58e79e");
    await userEvent.click(screen.getByRole("button", { name: "Request" }));
    const dialog = screen.getByRole("dialog", { name: "Rename Media" });
    await userEvent.clear(within(dialog).getByRole("textbox", { name: "Name" }));
    await userEvent.type(within(dialog).getByRole("textbox", { name: "Name" }), "Taken");
    await userEvent.click(within(dialog).getByRole("button", { name: "Rename" }));

    expect(await within(dialog).findByText("name already used")).toBeInTheDocument();
    expect(screen.getByRole("dialog", { name: "Rename Media" })).toBeInTheDocument();
    expect(selectFile).not.toHaveBeenCalled();
    expect(within(screen.getByRole("list", { name: "Listed Media", hidden: true })).getByText("3b58e79e")).toBeInTheDocument();
  });

  it("offers each selection action only for files with the required capability", () => {
    const media = { id: "1", name: "Tape", isMedia: true as const, media: Media.create({ id: 1n, name: "Tape", kind: MediaKind.TAPE }) };
    const position = { id: "1:file", name: "file", position: { id: 7n, signature: new Uint8Array([1]) } };

    for (const mediaAction of [InspectMediaAction, DeleteMediaAction]) {
      expect(mediaAction.fileFilter?.(media)).toBe(true);
      expect(mediaAction.fileFilter?.(position)).toBe(false);
    }
    expect(ScanMediaAction.fileFilter?.(media)).toBe(true);
    const volume = { ...media, media: Media.create({ id: 1n, name: "Volume", kind: MediaKind.VOLUME }) };
    expect(ScanMediaAction.fileFilter?.(volume)).toBe(true);
    expect(ImportPositionsAction.fileFilter?.(position)).toBe(true);
    expect(ImportPositionsAction.fileFilter?.({ ...position, position: { id: 7n, signature: new Uint8Array() } })).toBe(false);
    expect(ImportPositionsAction.fileFilter?.({ ...position, isDir: true })).toBe(true);
  });

  it("shows an integrated initial-load failure and retries without a fake file row", async () => {
    mediaList
      .mockReturnValueOnce({ response: Promise.reject(new Error("archive catalog unavailable")) })
      .mockReturnValueOnce(call({ media: [], hasMore: false }));
    render(
      <MemoryRouter>
        <MediaBrowser />
      </MemoryRouter>,
    );

    expect(await screen.findByText("Could not read this directory")).toBeInTheDocument();
    expect(screen.queryByText("Loading Media…")).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Retry" }));
    await waitFor(() => expect(mediaList).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(screen.queryByText("Could not read this directory")).not.toBeInTheDocument());
  });

  it("reads a Media list as a state instead of as an empty Library", async () => {
    let arrive!: (value: unknown) => void;
    mediaList.mockReturnValueOnce({ response: new Promise((resolve) => (arrive = resolve)) });
    render(
      <MemoryRouter>
        <MediaBrowser />
      </MemoryRouter>,
    );

    expect(await screen.findByText("Reading Media…")).toBeInTheDocument();
    expect(screen.queryByText("No Media yet")).not.toBeInTheDocument();
    await act(async () => arrive({ media: [], hasMore: false }));
    expect(await screen.findByText("No Media yet")).toBeInTheDocument();
    expect(screen.queryByText("Reading Media…")).not.toBeInTheDocument();
  });

  it("opens the common Scan configuration with the exact Media", async () => {
    mediaList.mockReturnValue(call({ media: [{ id: 7n, name: "Quarterly LTO-9 (mock)" }], hasMore: false }));
    const CurrentRoute = () => {
      const route = useLocation();
      return <output aria-label="Route">{route.pathname + route.search}</output>;
    };
    render(
      <MemoryRouter>
        <MediaBrowser />
        <CurrentRoute />
      </MemoryRouter>,
    );
    await waitFor(() => expect(mediaList).toHaveBeenCalled());
    await userEvent.click(screen.getByRole("button", { name: "Scan" }));
    expect(screen.getByLabelText("Route")).toHaveTextContent("/scan?media=7");
    expect(createScan).not.toHaveBeenCalled();
  });

  it("adds a whole Media's inventory directly, with a pending notice and a result naming its Unforged folder", async () => {
    mediaList.mockReturnValue(call({ media: [{ id: 7n, name: "Quarterly LTO-9 (mock)" }], hasMore: false }));
    let finish!: (value: unknown) => void;
    importPositions.mockReturnValueOnce({ response: new Promise((resolve) => (finish = resolve)) });
    render(
      <MemoryRouter>
        <MediaBrowser />
      </MemoryRouter>,
    );
    await waitFor(() => expect(mediaList).toHaveBeenCalled());
    expect(screen.queryByRole("button", { name: "Review what will be added" })).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Add existing inventory to Library" }));
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    expect(importPositions).toHaveBeenCalledExactlyOnceWith({ positionIds: [], mediaId: 7n });
    expect(toastInfo).toHaveBeenCalledWith("Adding to Library…", expect.objectContaining({ autoClose: false }));
    expect(toastSuccess).not.toHaveBeenCalled();
    await act(async () => finish({ fileCount: 3n, directoryCount: 1n, skippedFileCount: 0n, mergedCount: 2n }));
    await waitFor(() => expect(toastSuccess).toHaveBeenCalledExactlyOnceWith("Added to Library in Unforged/identity-7"));
    expect(createScan).not.toHaveBeenCalled();
  });

  it("does not silently pick a Media from a multi-selection", async () => {
    mediaList.mockReturnValue(
      call({
        media: [
          { id: 7n, name: "A" },
          { id: 8n, name: "B" },
        ],
        hasMore: false,
      }),
    );
    render(
      <MemoryRouter>
        <MediaBrowser />
      </MemoryRouter>,
    );
    await waitFor(() => expect(mediaList).toHaveBeenCalled());
    await userEvent.click(screen.getByRole("button", { name: "Scan" }));
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    expect(toastInfo).toHaveBeenCalledWith("Select one Media.");
    expect(createScan).not.toHaveBeenCalled();
  });

  it.each([
    [DeleteMediaAction, "Remove Media from Library?", "Remove", mediaDelete],
    [TrimLibraryAction, "Clean up Library?", "Clean up", libraryTrim],
  ] as const)("requires application confirmation for $0.id", async (operation, title, label, rpc) => {
    mediaList.mockReturnValue(call({ media: [], hasMore: false }));
    render(<ActionHarness operation={operation} />);
    await userEvent.click(screen.getByRole("button", { name: "Request" }));
    expect(rpc).not.toHaveBeenCalled();
    if (operation === DeleteMediaAction) {
      expect(screen.getByRole("dialog", { name: title })).toHaveTextContent("Keys stored in Tape profiles will also be removed.");
      expect(screen.getByRole("dialog", { name: title })).toHaveTextContent("Reading encrypted Tape will depend on a key copy you keep outside YATM.");
    }
    await userEvent.click(within(screen.getByRole("dialog", { name: title })).getByRole("button", { name: "Cancel" }));
    expect(rpc).not.toHaveBeenCalled();
    await userEvent.click(screen.getByRole("button", { name: "Request" }));
    await userEvent.click(within(screen.getByRole("dialog", { name: title })).getByRole("button", { name: label }));
    expect(rpc).toHaveBeenCalledOnce();
  });

  it.each(["added", "failed"])("adds selected inventory entries directly without a confirmation (%s)", async (outcome) => {
    mediaList.mockReturnValue(call({ media: [{ id: 7n, name: "Quarterly" }], hasMore: false }));
    if (outcome === "failed") importPositions.mockImplementation(() => ({ response: Promise.reject(new Error("Import offline")) }));
    render(<ActionHarness operation={ImportPositionsAction} />);
    await userEvent.click(await screen.findByRole("button", { name: "Open first Media" }));
    await userEvent.click(screen.getByRole("button", { name: "Request" }));
    await waitFor(() => expect(outcome === "failed" ? toastError : toastSuccess).toHaveBeenCalledOnce());
    expect(outcome === "failed" ? toastError : toastSuccess).toHaveBeenCalledWith(
      outcome === "failed" ? "Import offline" : "Added to Library in Unforged/identity-7",
    );
    expect(importPositions).toHaveBeenCalledExactlyOnceWith({ positionIds: [7n] });
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  });

  it("shows initial device loading and distinguishes an empty configured list", async () => {
    let finish!: (value: unknown) => void;
    deviceList.mockReturnValueOnce({ response: new Promise((resolve) => (finish = resolve)) });
    render(
      <InspectMediaDialog
        media={{ id: "7", name: "Tape", isDir: true, isMedia: true, media: Media.create({ id: 7n, kind: MediaKind.TAPE }) }}
        onClose={vi.fn()}
      />,
    );
    expect(await screen.findByRole("status")).toHaveTextContent("Loading devices");
    expect(screen.queryByText("No Tape drive is configured.")).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Refresh devices" })).toBeDisabled();
    await act(async () => finish({ devices: [] }));
    expect(await screen.findByText("No Tape drive is configured.")).toBeInTheDocument();
    expect(mediaInspect).not.toHaveBeenCalled();
  });

  it("recovers an unknown failed device list with a passive refresh", async () => {
    deviceList.mockImplementationOnce(() => ({ response: Promise.reject(new Error("Device list offline")) }));
    render(
      <InspectMediaDialog
        media={{ id: "7", name: "Tape", isDir: true, isMedia: true, media: Media.create({ id: 7n, kind: MediaKind.TAPE }) }}
        onClose={vi.fn()}
      />,
    );
    expect(await screen.findByText("Device list offline")).toBeInTheDocument();
    expect(screen.queryByText("No Tape drive is configured.")).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Refresh devices" }));
    await waitFor(() => expect(screen.queryByText("Device list offline")).not.toBeInTheDocument());
    expect(mediaInspect).not.toHaveBeenCalled();
    await userEvent.click(screen.getByRole("combobox", { name: "Tape device" }));
    await userEvent.click(screen.getByRole("option", { name: "/dev/nst0" }));
    await waitFor(() => expect(mediaInspect).toHaveBeenCalledOnce());
  });

  it("inspects the disc in a Disc device, listing Disc devices only", async () => {
    deviceList.mockReturnValue(
      call({
        devices: [
          { device: "/dev/nst0", busy: false, detail: "", kind: DeviceKind.TAPE },
          { device: "/dev/sr0", busy: false, detail: "", kind: DeviceKind.DISC },
        ],
      }),
    );
    mediaInspect.mockReturnValue(
      call({
        identity: "4f1c0a2b3c4d5e6f",
        profile: { label: "PHOTOS", kind: { oneofKind: "disc", disc: {} } },
      }),
    );
    render(
      <InspectMediaDialog
        media={{
          id: "9",
          name: "Photos",
          isDir: true,
          isMedia: true,
          media: Media.create({ id: 9n, name: "Photos", kind: MediaKind.DISC, identity: "4f1c0a2b3c4d5e6f" }),
        }}
        onClose={vi.fn()}
      />,
    );

    // The only Disc device is chosen, inspected as a Disc target, and its facts are shown.
    await waitFor(() => expect(mediaInspect).toHaveBeenCalledOnce());
    expect(mediaInspect).toHaveBeenCalledWith({ kind: MediaKind.DISC, device: "/dev/sr0", identity: undefined });
    // The filesystem UUID is the identity.
    expect(await screen.findByText("Filesystem label: PHOTOS")).toBeInTheDocument();
    expect(screen.getByText("4f1c0a2b3c4d5e6f")).toBeInTheDocument();
    expect(screen.getByRole("combobox", { name: "Disc device" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /create|register/i })).not.toBeInTheDocument();
  });

  it("inspects a Volume on a Hard disk chosen from the listed disks, never a Tape or Disc device", async () => {
    deviceList.mockReturnValue(
      call({
        devices: [
          { device: "/dev/nst0", busy: false, detail: "", kind: DeviceKind.TAPE },
          { device: "/dev/sr0", busy: false, detail: "", kind: DeviceKind.DISC },
          { device: "/dev/disk/by-id/ata-A", busy: false, detail: "", kind: DeviceKind.VOLUME, state: DeviceState.USABLE, capacityBytes: 8n << 30n },
          {
            device: "/dev/disk/by-id/ata-B",
            busy: false,
            detail: "mounted at /mnt/b",
            kind: DeviceKind.VOLUME,
            state: DeviceState.MOUNTED_ELSEWHERE,
            capacityBytes: 1n,
          },
        ],
        scriptGroups: [],
      }),
    );
    mediaInspect.mockReturnValue(
      call({
        identity: "8d1f",
        profile: { type: "HDD", serialNumber: "SN1", label: "ARCHIVE", kind: { oneofKind: "volume", volume: { sequentialWrite: false } } },
        recommendedScriptGroup: "ext4",
      }),
    );
    render(
      <InspectMediaDialog
        media={{
          id: "9",
          name: "Backup",
          isDir: true,
          isMedia: true,
          media: Media.create({ id: 9n, name: "Backup", kind: MediaKind.VOLUME, identity: "8d1f" }),
        }}
        onClose={vi.fn()}
      />,
    );

    // Nothing is inspected until a disk is chosen; the unusable disk is disabled and says why.
    await userEvent.click(await screen.findByRole("combobox", { name: "Hard disk" }));
    expect(screen.queryByRole("option", { name: /nst0|sr0/ })).not.toBeInTheDocument();
    expect(screen.getByRole("option", { name: /ata-B.*mounted at \/mnt\/b/ })).toHaveAttribute("aria-disabled", "true");
    expect(mediaInspect).not.toHaveBeenCalled();
    await userEvent.click(screen.getByRole("option", { name: /ata-A/ }));

    await waitFor(() => expect(mediaInspect).toHaveBeenCalledExactlyOnceWith({ kind: MediaKind.VOLUME, device: "/dev/disk/by-id/ata-A", identity: undefined }));
    expect(await screen.findByText("Recommended Script group: ext4")).toBeInTheDocument();
    expect(screen.getByText("Type: HDD")).toBeInTheDocument();
    expect(screen.getByText("Serial number: SN1")).toBeInTheDocument();
    expect(screen.getByText("Filesystem label: ARCHIVE")).toBeInTheDocument();
  });

  it("retries a failed Hard disk inspection", async () => {
    deviceList.mockReturnValue(
      call({
        devices: [{ device: "/dev/disk/by-id/ata-A", busy: false, detail: "", kind: DeviceKind.VOLUME, state: DeviceState.USABLE, capacityBytes: 8n << 30n }],
        scriptGroups: [],
      }),
    );
    mediaInspect.mockImplementationOnce(() => ({ response: Promise.reject(new Error("Inspection offline")) }));
    mediaInspect.mockReturnValueOnce(
      call({ identity: "8d1f", profile: { type: "HDD", serialNumber: "SN1", label: "", kind: { oneofKind: "volume", volume: { sequentialWrite: false } } } }),
    );
    render(
      <InspectMediaDialog
        media={{
          id: "9",
          name: "Backup",
          isDir: true,
          isMedia: true,
          media: Media.create({ id: 9n, name: "Backup", kind: MediaKind.VOLUME, identity: "8d1f" }),
        }}
        onClose={vi.fn()}
      />,
    );

    await userEvent.click(await screen.findByRole("combobox", { name: "Hard disk" }));
    await userEvent.click(screen.getByRole("option", { name: /ata-A/ }));
    expect(await screen.findByText("Inspection offline")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByText("Serial number: SN1")).toBeInTheDocument();
    expect(mediaInspect).toHaveBeenCalledTimes(2);
    expect(screen.queryByText("Inspection offline")).not.toBeInTheDocument();
  });

  it("clears the chosen Hard disk when a refresh shows it is no longer usable", async () => {
    const disks = (state: DeviceState) =>
      call({
        devices: [{ device: "/dev/disk/by-id/ata-A", busy: false, detail: "mounted at /mnt/a", kind: DeviceKind.VOLUME, state, capacityBytes: 1n }],
        scriptGroups: [],
      });
    deviceList.mockReturnValueOnce(disks(DeviceState.USABLE)).mockReturnValueOnce(disks(DeviceState.MOUNTED_ELSEWHERE));
    mediaInspect.mockReturnValue(
      call({ identity: "8d1f", profile: { type: "HDD", serialNumber: "", label: "", kind: { oneofKind: "volume", volume: { sequentialWrite: false } } } }),
    );
    render(
      <InspectMediaDialog
        media={{
          id: "9",
          name: "Backup",
          isDir: true,
          isMedia: true,
          media: Media.create({ id: 9n, name: "Backup", kind: MediaKind.VOLUME, identity: "8d1f" }),
        }}
        onClose={vi.fn()}
      />,
    );
    await userEvent.click(await screen.findByRole("combobox", { name: "Hard disk" }));
    await userEvent.click(screen.getByRole("option", { name: /ata-A/ }));
    await waitFor(() => expect(mediaInspect).toHaveBeenCalledOnce());
    expect(await screen.findByText("Type: HDD")).toBeInTheDocument();

    await userEvent.click(screen.getByRole("button", { name: "Refresh devices" }));
    await waitFor(() => expect(screen.queryByText("Type: HDD")).not.toBeInTheDocument());
  });

  it("does not substitute the selected Library identity for an unreadable Tape barcode", async () => {
    const onClose = vi.fn();
    render(
      <InspectMediaDialog
        media={{ id: "7", name: "Tape", isDir: true, isMedia: true, media: Media.create({ id: 7n, name: "Tape", kind: MediaKind.TAPE, identity: "ABC001" }) }}
        onClose={onClose}
      />,
    );

    const dialog = screen.getByRole("dialog", { name: "Tape · Properties" });
    expect(dialog.querySelector(".detail-surface")).toBeInTheDocument();
    await userEvent.click(within(dialog).getByRole("button", { name: "Close details" }));
    expect(onClose).toHaveBeenCalledOnce();
    await waitFor(() => expect(mediaInspect).toHaveBeenCalledTimes(1));
    expect(mediaInspect).toHaveBeenCalledWith({ kind: MediaKind.TAPE, device: "/dev/nst0", identity: undefined });
  });

  it("loads additional Media and Position pages with stable cursors", async () => {
    // Return two deterministic pages for both levels of the browser.
    mediaList
      .mockReturnValueOnce(call({ media: [{ id: 1n, name: "First" }], hasMore: true }))
      .mockReturnValueOnce(call({ media: [{ id: 2n, name: "Second" }], hasMore: false }));
    mediaGetPositions
      .mockReturnValueOnce(call({ positions: [{ fileId: 10n, mediaId: 1n, path: "a/" }], hasMore: true }))
      .mockReturnValueOnce(call({ positions: [{ fileId: 11n, mediaId: 1n, path: "b/" }], hasMore: false }));
    const { result } = renderHook(
      () =>
        useMediaBrowser(
          () => {},
          () => {},
          () => {},
        ),
      { wrapper: AppStateProvider },
    );

    // Wait for the first real page instead of matching the initial null loading placeholder.
    await waitFor(() => expect(result.current.browserProps.files).toHaveLength(2));
    expect(mediaList).toHaveBeenNthCalledWith(1, {
      param: { oneofKind: "list", list: { kinds: [], beforeId: undefined, limit: 100n, query: "" } },
    });
    expect(mediaList).toHaveBeenLastCalledWith({
      param: { oneofKind: "list", list: { kinds: [], beforeId: 1n, limit: 100n, query: "" } },
    });

    // Opening the first Media reads its Positions through the cursor of each page.
    const mediaFolder = { id: "1", name: "First", isDir: true };
    act(() => result.current.browserProps.onFileAction(action("open_files", mediaFolder)));
    await waitFor(() => expect(mediaGetPositions).toHaveBeenCalledTimes(2));
    expect(mediaGetPositions).toHaveBeenLastCalledWith({
      id: 1n,
      directory: "",
      health: [],
      limit: 1000n,
      afterPath: "a/",
    });
  });

  it("publishes later pages only as they double the list, and the last one", async () => {
    mediaList.mockReturnValue(call({ media: [], hasMore: false }));
    let answer!: (value: unknown) => void;
    mediaGetPositions.mockImplementation(() => ({ response: new Promise((resolve) => (answer = resolve)) }));
    const { result } = renderHook(
      () =>
        useMediaBrowser(
          () => {},
          () => {},
          () => {},
        ),
      { wrapper: AppStateProvider },
    );
    await waitFor(() => expect(mediaList).toHaveBeenCalled());
    act(() => result.current.browserProps.onFileAction(action("open_files", { id: "1", name: "First", isDir: true })));

    // Answer one page at a time and note how many rows are listed after each.
    const listed: number[] = [];
    for (let page = 1; page <= 7; page++) {
      await waitFor(() => expect(mediaGetPositions).toHaveBeenCalledTimes(page));
      await act(async () => answer({ positions: [{ fileId: BigInt(page), mediaId: 1n, path: `${page}/` }], hasMore: page < 7 }));
      listed.push(result.current.browserProps.files.filter(Boolean).length);
    }
    expect(listed).toEqual([1, 2, 2, 4, 4, 4, 7]);
  });

  it("reports one selected recorded file for the panel and opens nothing", async () => {
    mediaList.mockReturnValue(call({ media: [], hasMore: false }));
    const selectFile = vi.fn();
    const { result } = renderHook(
      () =>
        useMediaBrowser(
          () => {},
          () => {},
          selectFile,
        ),
      { wrapper: AppStateProvider },
    );
    await waitFor(() => expect(mediaList).toHaveBeenCalled());

    const file = {
      id: "1:path/file.txt",
      name: "file.txt",
      isDir: false,
      position: { id: 42n, signature: new Uint8Array([1]) },
      detailsAvailable: true as const,
    };
    act(() => result.current.browserProps.onFileAction(action("change_selection", undefined, [file])));
    expect(selectFile).toHaveBeenLastCalledWith(file);

    // Opening a recorded file has no bytes to open and no dialog to raise.
    act(() => result.current.browserProps.onFileAction(action("open_files", file)));
    expect(selectFile).toHaveBeenCalledTimes(1);

    // A multi-selection has no single subject, so the panel clears.
    act(() => result.current.browserProps.onFileAction(action("change_selection", undefined, [file, file])));
    expect(selectFile).toHaveBeenLastCalledWith(null);
  });

  it("never details a row that is not a recorded file", async () => {
    mediaList.mockReturnValue(call({ media: [], hasMore: false }));
    const viewFile = vi.fn();
    const { result } = renderHook(
      () =>
        useMediaBrowser(
          () => {},
          () => {},
          viewFile,
        ),
      { wrapper: AppStateProvider },
    );
    await waitFor(() => expect(mediaList).toHaveBeenCalled());

    const file = { id: "1:path/unlinked.txt", name: "unlinked.txt", isDir: false, detailsAvailable: false };
    act(() => result.current.browserProps.onFileAction(action("change_selection", undefined, [file])));

    expect(viewFile).toHaveBeenLastCalledWith(null);
  });
});
