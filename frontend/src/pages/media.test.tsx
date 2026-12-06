import { act, renderHook, screen, waitFor, within } from "@testing-library/react";
import { render } from "@/state/test-render";
import { MemoryRouter, useLocation } from "react-router";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { ChonkyActions, type ChonkyFileActionData, type FileData } from "@samuelncui/chonky";

import { DeleteMediaAction, RenameMediaAction, InspectMediaAction, LoadMoreAction, ScanMediaAction, ImportPositionsAction, TrimLibraryAction } from "@/actions";
import { DeviceKind, DeviceState, GeneralSettings, Media, MediaAccess, MediaKind, Position, SettingsGroup, SettingsValue } from "@/entity";
import { loadCommittedSettings } from "@/components/settings-editor";
import { AppStateProvider } from "@/state/react";
import { createAppStore } from "@/state/store";

const {
  deviceList,
  mediaGetPositions,
  mediaInspect,
  mediaList,
  mediaDelete,
  mediaRename,
  libraryTrim,
  importPositions,
  createScan,
  settingsGet,
  settingsUpdate,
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
  libraryTrim: vi.fn(),
  importPositions: vi.fn(),
  createScan: vi.fn(),
  settingsGet: vi.fn(),
  settingsUpdate: vi.fn(),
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
  },
  cli: { trim: libraryTrim },
  filesCli: { importPositions },
  scanJobCli: { create: createScan },
  settingsCli: { get: settingsGet, update: settingsUpdate },
  convertMedia: (values: Array<{ id: bigint; name: string }>) =>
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

vi.mock("react-toastify", () => ({ toast: { info: toastInfo, error: toastError, success: toastSuccess } }));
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

const call = <T,>(response: T) => ({ response: Promise.resolve(response) });
const librarySettings = (settings: Partial<GeneralSettings> = {}) =>
  SettingsValue.create({ value: { oneofKind: "general", general: GeneralSettings.create({ confirmRemove: true, ...settings }) } });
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
  mediaRename.mockReturnValue(call({ media: Media.create({ id: 7n, name: "HSH721414ALN6M0 SN0A1B2C" }) }));
  libraryTrim.mockReturnValue(call({}));
  importPositions.mockReturnValue(call({ fileIds: [8n], fileCount: 1n, directoryCount: 0n, existingCount: 0n, skippedFileCount: 0n }));
  createScan.mockReturnValue(call({ job: { id: 20n } }));
  settingsGet.mockReset().mockReturnValue(call({ value: librarySettings() }));
  settingsUpdate.mockReset().mockImplementation(({ value }: { value: SettingsValue }) => call({ value: SettingsValue.clone(value) }));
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
    await userEvent.type(input, "HSH721414ALN6M0 SN0A1B2C");
    await userEvent.click(within(dialog).getByRole("button", { name: "Rename" }));
    await waitFor(() => expect(mediaRename).toHaveBeenCalledWith({ id: 7n, name: "HSH721414ALN6M0 SN0A1B2C" }));
    await waitFor(() => expect(selectFile).toHaveBeenCalledWith(expect.objectContaining({ id: "7", name: "HSH721414ALN6M0 SN0A1B2C" })));
    // The listed row is replaced by the renamed Media.
    const listed = within(screen.getByRole("list", { name: "Listed Media" }));
    expect(listed.getByText("HSH721414ALN6M0 SN0A1B2C")).toBeInTheDocument();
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

  it("asks with the dry run before admitting a whole Media's inventory", async () => {
    mediaList.mockReturnValue(call({ media: [{ id: 7n, name: "Quarterly LTO-9 (mock)" }], hasMore: false }));
    importPositions.mockReturnValue(call({ fileIds: [], fileCount: 3n, directoryCount: 1n, existingCount: 2n, skippedFileCount: 0n }));
    render(
      <MemoryRouter>
        <MediaBrowser />
      </MemoryRouter>,
    );
    await waitFor(() => expect(mediaList).toHaveBeenCalled());
    await userEvent.click(screen.getByRole("button", { name: "Add existing inventory to Library" }));
    const dialog = await screen.findByRole("dialog", { name: "Add existing inventory to Library" });
    expect(await within(dialog).findByText(/3 files from Quarterly LTO-9 \(mock\) will be added/)).toBeInTheDocument();
    expect(importPositions).toHaveBeenCalledExactlyOnceWith({ positionIds: [], mediaId: 7n, dryrun: true }, expect.anything());
    expect(createScan).not.toHaveBeenCalled();
    await userEvent.click(within(dialog).getByRole("button", { name: "Add to Library" }));
    await waitFor(() => expect(importPositions).toHaveBeenCalledTimes(2));
    expect(importPositions).toHaveBeenLastCalledWith({ positionIds: [], mediaId: 7n, dryrun: false });
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(toastSuccess).toHaveBeenCalledWith(expect.stringContaining("Added 3 Files to Library"));
  });

  it("reviews a whole Media's inventory with the dry run alone and writes nothing on cancel", async () => {
    mediaList.mockReturnValue(call({ media: [{ id: 7n, name: "Quarterly LTO-9 (mock)" }], hasMore: false }));
    render(
      <MemoryRouter>
        <MediaBrowser />
      </MemoryRouter>,
    );
    await waitFor(() => expect(mediaList).toHaveBeenCalled());
    await userEvent.click(screen.getByRole("button", { name: "Review what will be added" }));
    const dialog = await screen.findByRole("dialog", { name: "Add existing inventory to Library" });
    await within(dialog).findByText(/files from Quarterly LTO-9 \(mock\) will be added/);
    await userEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    expect(importPositions).toHaveBeenCalledExactlyOnceWith({ positionIds: [], mediaId: 7n, dryrun: true }, expect.anything());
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
    [ImportPositionsAction, "Add to Library?", "Add files", importPositions],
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

  it("offers to stop confirming added inventory entries and stores a ticked choice in Library settings", async () => {
    mediaList.mockReturnValue(call({ media: [], hasMore: false }));
    render(<ActionHarness operation={ImportPositionsAction} />);
    await userEvent.click(screen.getByRole("button", { name: "Request" }));
    const dialog = screen.getByRole("dialog", { name: "Add to Library?" });
    await userEvent.click(within(dialog).getByRole("checkbox", { name: "Don’t show this again" }));
    expect(settingsUpdate).not.toHaveBeenCalled();
    await userEvent.click(within(dialog).getByRole("button", { name: "Add files" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(importPositions).toHaveBeenCalledExactlyOnceWith({ positionIds: [7n], dryrun: false });
    expect(settingsUpdate).toHaveBeenCalledExactlyOnceWith({
      value: { value: { oneofKind: "general", general: GeneralSettings.create({ confirmRemove: true, skipAddEntriesConfirmation: true }) } },
    });
    expect(toastInfo).not.toHaveBeenCalled();

    // The stored choice adds the next selection directly.
    await userEvent.click(screen.getByRole("button", { name: "Request" }));
    await waitFor(() => expect(importPositions).toHaveBeenCalledTimes(2));
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    expect(settingsUpdate).toHaveBeenCalledOnce();
  });

  it.each(["added", "failed"])("adds inventory entries without a dialog once that confirmation is skipped (%s)", async (outcome) => {
    mediaList.mockReturnValue(call({ media: [], hasMore: false }));
    settingsGet.mockReturnValue(call({ value: librarySettings({ skipAddEntriesConfirmation: true }) }));
    if (outcome === "failed") importPositions.mockImplementation(() => ({ response: Promise.reject(new Error("Import offline")) }));
    const store = createAppStore();
    await loadCommittedSettings(store, SettingsGroup.GENERAL);
    render(<ActionHarness operation={ImportPositionsAction} />, { store });
    await userEvent.click(screen.getByRole("button", { name: "Request" }));
    await waitFor(() => expect(outcome === "failed" ? toastError : toastSuccess).toHaveBeenCalledOnce());
    expect(outcome === "failed" ? toastError : toastSuccess).toHaveBeenCalledWith(outcome === "failed" ? "Import offline" : "Added 1 Files to Library");
    expect(importPositions).toHaveBeenCalledExactlyOnceWith({ positionIds: [7n], dryrun: false });
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    expect(settingsUpdate).not.toHaveBeenCalled();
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
      limit: 200n,
      afterPath: "a/",
    });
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
