import { PreviewSettings } from "@/entity";
import type { PropsWithChildren, ReactNode } from "react";
import { act, screen, waitFor, within } from "@testing-library/react";
import { render } from "@/state/test-render";
import { createAppStore, type AppStore } from "@/state/store";
import { addSelectionEntries } from "@/state/selections";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Navigate, Routes, Route, useParams } from "react-router";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { photosSeries, seriesReply } from "@/test/media-series";
import { ArchiveJobSpec, CreateArchiveJobRequest, File, FileScope, FileOperationKind, FileKind, EntryKind, PreviewPolicy, FileSelection } from "@/entity";

const { archiveCreate, latest, parents, estimate, capabilities, previewSettings, listSeries, inspectSeries } = vi.hoisted(() => ({
  listSeries: vi.fn(),
  inspectSeries: vi.fn(),
  archiveCreate: vi.fn(),
  latest: vi.fn(),
  parents: vi.fn(),
  estimate: vi.fn(),
  capabilities: vi.fn(),
  previewSettings: vi.fn(),
}));
vi.mock("@/api", async (original) => ({
  ...(await original<typeof import("@/api")>()),
  archiveJobCli: {
    create: archiveCreate,
    getCreation: latest,
    estimate,
  },
  mediaCli: { listSeries, inspectSeries },
  previewCli: { getCapabilities: capabilities },
  // The Preview policy select reads the generation group, not the Library group.
  settingsCli: { get: previewSettings },
  filesCli: {
    get: ({ reference }: any) => ({
      response: parents({ id: reference.target.fileId }).response.then((reply: any) => ({
        detail: {
          entry: { name: reply.parents.at(-1)?.name, kind: reply.parents.at(-1)?.kind === FileKind.DIRECTORY ? EntryKind.DIRECTORY : EntryKind.FILE },
          organization: {
            path: reply.parents
              .filter((file: any) => file.id !== 0n)
              .map((file: any) => file.name)
              .join("/"),
          },
        },
      })),
    }),
  },
}));
vi.mock("@/components/use-file-browser", () => ({
  useFileBrowser: () => ({
    refresh: async () => {},
    scope: FileScope.ALL,
    files: [],
    selector: <button>Library</button>,
    browserProps: { files: [], onFileAction: vi.fn() },
  }),
}));
vi.mock("@samuelncui/chonky", async (original) => {
  const actual = await original<typeof import("@samuelncui/chonky")>();
  const { forwardRef } = await import("react");
  return {
    ...actual,
    FileBrowser: forwardRef(({ children, onFileAction }: PropsWithChildren<{ onFileAction: (action: unknown) => void }>, _ref) => (
      <div>
        {children}
        <button
          onClick={() =>
            onFileAction({
              id: "add_job_selection",
              state: {
                selectedFilesForAction: [
                  {
                    id: "7",
                    operationReference: { target: { oneofKind: "fileId" as const, fileId: 7n } },
                    libraryFileID: 7n,
                    name: "photo.jpg",
                    allowedOperations: [FileOperationKind.ARCHIVE],
                  },
                  {
                    id: "8",
                    operationReference: { target: { oneofKind: "fileId" as const, fileId: 8n } },
                    libraryFileID: 8n,
                    name: "notes.md",
                    allowedOperations: [FileOperationKind.ARCHIVE],
                  },
                ],
              },
            })
          }
        >
          Add two files
        </button>
        <button
          onClick={() =>
            onFileAction({
              id: "add_job_selection",
              state: {
                selectedFilesForAction: [
                  {
                    id: "9",
                    operationReference: { target: { oneofKind: "fileId" as const, fileId: 9n } },
                    libraryFileID: 9n,
                    name: "Plans",
                    isDir: true,
                    allowedOperations: [FileOperationKind.ARCHIVE],
                  },
                ],
              },
            })
          }
        >
          Add another directory
        </button>
        <button
          onClick={() =>
            onFileAction({
              id: "move_files",
              payload: {
                sourceInstanceId: "select-archive",
                destination: { id: "waitlist:archive" },
                files: [
                  {
                    id: "7",
                    operationReference: { target: { oneofKind: "fileId" as const, fileId: 7n } },
                    libraryFileID: 7n,
                    name: "photo.jpg",
                    allowedOperations: [FileOperationKind.ARCHIVE],
                  },
                ],
              },
            })
          }
        >
          Drag to waitlist
        </button>
        <button
          onClick={() =>
            onFileAction({
              id: "move_files",
              payload: {
                sourceInstanceId: "select-archive",
                destination: { id: "some-physical-directory" },
                files: [{ id: "8", operationReference: { target: { oneofKind: "fileId" as const, fileId: 8n } }, libraryFileID: 8n, name: "notes.md" }],
              },
            })
          }
        >
          Drag to directory
        </button>
      </div>
    )),
    FileNavbar: () => null,
    FileToolbar: () => null,
    FileList: () => null,
    FileContextMenu: () => null,
  };
});
import { ArchiveBrowser } from "./archive";
vi.mock("@/components/selection-waitlist", async (original) => ({
  ...(await original<typeof import("@/components/selection-waitlist")>()),
  SelectionWaitlist: ({
    entries,
    onRemove,
    footer,
  }: {
    entries: import("@/components/selection-waitlist").SelectionEntry[];
    onRemove: (keys: Set<string>) => void;
    footer?: ReactNode;
  }) => (
    <div>
      <span>Selected · {entries.length}</span>
      {entries.map((entry) => (
        <div key={entry.key}>
          <span>{entry.path}</span>
          {entry.isDir && <span>Browsable folder</span>}
          <button onClick={() => onRemove(new Set([entry.key]))}>Remove</button>
        </div>
      ))}
      {footer}
    </div>
  ),
}));
const call = (value: unknown) => ({ response: Promise.resolve(value) });
const Destination = () => <div>Job {useParams().id}</div>;
// The form mounts with its starting options once the latest Archive read settles.
const settled = async () => {
  await screen.findByRole("button", { name: "Archive…" });
};
const show = async (store?: AppStore, path = "/archive") => {
  const page = render(
    <MemoryRouter initialEntries={[path]}>
      <Routes>
        <Route path="/archive" element={<ArchiveBrowser />} />
        <Route path="/jobs/:id" element={<Destination />} />
      </Routes>
    </MemoryRouter>,
    { store },
  );
  // A form opened to close a series starts with its dialog, which hides the page behind it.
  if (path === "/archive") await settled();
  return page;
};
const configure = () => userEvent.click(screen.getByRole("button", { name: "Archive…" }));
beforeEach(() => {
  capabilities.mockReturnValue(call({ available: true }));
  previewSettings.mockReturnValue(call({ value: { value: { oneofKind: "preview", preview: PreviewSettings.create({ enabled: true }) } } }));
  vi.clearAllMocks();
  sessionStorage.clear();
  localStorage.clear();
  archiveCreate.mockReturnValue(call({ job: { id: 42n } }));
  // No Archive was created before.
  latest.mockReturnValue(call({}));
  parents.mockImplementation(({ id }: { id: bigint }) =>
    call({
      parents: [
        File.create({ id: 3n, name: id === 9n ? "Work" : "Trips" }),
        File.create({ id, name: id === 7n ? "photo.jpg" : id === 8n ? "notes.md" : "Plans" }),
      ],
    }),
  );
});
describe("closing a Media series instead of archiving files", () => {
  const closing = () => screen.findByRole("dialog", { name: "Close a Media series" });
  const prepare = () => screen.getByRole("button", { name: "Prepare archive" });
  const submitted = () => archiveCreate.mock.calls[0][0] as CreateArchiveJobRequest;
  beforeEach(() => {
    listSeries.mockReturnValue(call({ series: [photosSeries], hasMore: false }));
    inspectSeries.mockReturnValue(call(seriesReply()));
  });

  it("chooses an open series without a file selection and hides the file options", async () => {
    await show();
    expect(screen.getByRole("button", { name: "Archive…" })).toBeDisabled();
    await userEvent.click(screen.getByRole("button", { name: "Close a Media series…" }));
    const dialog = await closing();
    expect(prepare()).toBeDisabled();
    expect(within(dialog).queryByRole("textbox", { name: "Target Media count" })).not.toBeInTheDocument();
    expect(within(dialog).queryByRole("combobox", { name: "Previews" })).not.toBeInTheDocument();
    expect(within(dialog).queryByRole("button", { name: /^Advanced/ })).not.toBeInTheDocument();
    await userEvent.click(within(dialog).getByRole("combobox", { name: "Media series" }));
    await userEvent.click(await screen.findByRole("option", { name: /^Photos 2026/ }));
    // 9 shards of 100 GiB at the closing peak of a 4+2 series.
    expect(
      await within(dialog).findByText(
        "Writes the remaining parity shards to at most 2 closing Media, each a new one. After the first, the series accepts no more members. The parity-shard scratch directory needs up to 900 GB.",
      ),
    ).toBeVisible();
    await userEvent.click(prepare());
    expect(await screen.findByText("Job 42")).toBeInTheDocument();
    expect(submitted()).toEqual({ priority: 1n, spec: ArchiveJobSpec.create({ closeSeriesId: 5n }), previewPolicy: PreviewPolicy.NONE, forceRehash: false });
    expect(submitted().spec).not.toHaveProperty("targetMediaCount");
  });

  it("opens prefilled from the series page and keeps the unsent file selection", async () => {
    // The latest Archive's file options do not carry into closing a series.
    latest.mockReturnValue(
      call({
        request: CreateArchiveJobRequest.create({ previewPolicy: PreviewPolicy.MISSING_ONLY, spec: { targetMediaCount: 3, writeSignatureCache: false } }),
      }),
    );
    const store = createAppStore();
    addSelectionEntries(store, "archive", [
      {
        key: "7",
        name: "photo.jpg",
        path: "Trips/photo.jpg",
        selection: FileSelection.create({ target: { oneofKind: "library", library: { fileId: 7n } }, scope: FileScope.ALL }),
      },
    ]);
    await show(store, "/archive?close_series=5");
    const dialog = await closing();
    await waitFor(() => expect(within(dialog).getByRole("combobox", { name: "Media series" })).toHaveValue("Photos 2026 · 4+2 · shard size 100 GB"));
    expect(inspectSeries).toHaveBeenCalledWith({ id: 5n }, { abort: expect.any(AbortSignal) });
    await userEvent.click(prepare());
    expect(await screen.findByText("Job 42")).toBeInTheDocument();
    expect(submitted()).toEqual({ priority: 1n, spec: ArchiveJobSpec.create({ closeSeriesId: 5n }), previewPolicy: PreviewPolicy.NONE, forceRehash: false });
    expect(store.getState().selections.archive.entries).toHaveLength(1);
  });

  it("returns to the file options when the dialog opens for the selection", async () => {
    await show();
    await userEvent.click(screen.getByRole("button", { name: "Add two files" }));
    await screen.findByText("Selected · 2");
    await userEvent.click(screen.getByRole("button", { name: "Close a Media series…" }));
    await userEvent.click(within(await closing()).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Archive…" })).toBeVisible());
    await configure();
    expect(await screen.findByRole("dialog", { name: "Archive" })).toBeVisible();
    expect(screen.getByRole("textbox", { name: "Target Media count" })).toBeVisible();
    await userEvent.click(prepare());
    expect(await screen.findByText("Job 42")).toBeInTheDocument();
    expect(submitted().spec?.closeSeriesId).toBeUndefined();
    expect(submitted().spec?.selections).toHaveLength(2);
  });

  it.each([
    { name: "a closed series", reply: { series: { ...photosSeries, closedAtNs: 1n } }, reason: "This series is already closed." },
    { name: "a series without members", reply: { members: [] }, reason: "This series has no members, so there is no parity to write." },
  ])("does not submit $name", async ({ reply, reason }) => {
    inspectSeries.mockReturnValue(call(seriesReply(reply)));
    await show(undefined, "/archive?close_series=5");
    expect(await within(await closing()).findByText(reason)).toBeVisible();
    expect(prepare()).toBeDisabled();
  });

  it("says what to configure while a scratch directory is not configured and retries a failed read", async () => {
    inspectSeries.mockImplementationOnce(() => ({ response: Promise.reject(new Error("Library offline")) }));
    inspectSeries.mockReturnValue(call(seriesReply({ parityShardScratchBytes: undefined })));
    await show(undefined, "/archive?close_series=5");
    const dialog = await closing();
    expect(await within(dialog).findByText("Library offline")).toBeVisible();
    expect(prepare()).toBeDisabled();
    await userEvent.click(within(dialog).getByRole("button", { name: "Retry" }));
    expect(
      await within(dialog).findByText(/set paths\.data_shard_scratch and paths\.parity_shard_scratch in config\.yaml and restart the service/),
    ).toBeVisible();
  });
});

describe("Unified Archive selection", () => {
  it("retains folder browsing for a selection opened from the Files page", async () => {
    parents.mockReturnValue(call({ parents: [File.create({ id: 9n, name: "Plans", kind: FileKind.DIRECTORY })] }));
    render(
      <MemoryRouter initialEntries={["/start"]}>
        <Routes>
          <Route
            path="/start"
            element={
              <Navigate
                to="/archive"
                state={{
                  selections: [
                    {
                      selection: FileSelection.create({ target: { oneofKind: "library", library: { fileId: 9n } }, scope: FileScope.ALL }),
                      name: "Plans",
                      path: "Plans",
                      isDir: true,
                    },
                  ],
                }}
              />
            }
          />
          <Route path="/archive" element={<ArchiveBrowser />} />
        </Routes>
      </MemoryRouter>,
    );
    await settled();
    expect(await screen.findByText("Browsable folder")).toBeInTheDocument();
    expect(screen.getByText("Selected · 1")).toBeInTheDocument();
  });

  it("accepts the shared drag completion only for its waitlist and never turns it into a directory operation", async () => {
    await show();
    await userEvent.click(screen.getByRole("button", { name: "Drag to directory" }));
    expect(screen.getByText("Selected · 0")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Drag to waitlist" }));
    expect(await screen.findByText("Selected · 1")).toBeInTheDocument();
    await configure();
    expect(screen.getByRole("button", { name: "Prepare archive" })).toBeEnabled();
    expect(estimate).not.toHaveBeenCalled();
    expect(archiveCreate).not.toHaveBeenCalled();
  });
  it("enables Create at once without requesting any estimate and submits the selections", async () => {
    await show();
    await userEvent.click(screen.getByRole("button", { name: "Add two files" }));
    await screen.findByText("Selected · 2");
    await configure();
    expect(screen.getByRole("button", { name: "Prepare archive" })).toBeEnabled();
    expect(screen.queryByText(/Estimating|already reach|files? has no linked original|sizes unknown/)).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Prepare archive" }));
    expect(await screen.findByText("Job 42")).toBeInTheDocument();
    expect(archiveCreate).toHaveBeenCalledOnce();
    expect(archiveCreate.mock.calls[0][0].spec.selections).toHaveLength(2);
    expect(estimate).not.toHaveBeenCalled();
  });
  it("shows selection paths without counts in the dialog", async () => {
    await show();
    expect(screen.queryByText(/Drag files or folders here/)).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Add two files" }));
    await configure();
    expect(screen.getByText("Trips/photo.jpg")).toBeInTheDocument();
    expect(screen.getByText("Trips/notes.md")).toBeInTheDocument();
    expect(screen.queryByText(/known|Output paths|Estimate only|hashed during preparation/)).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Prepare archive" })).toBeEnabled();
  });
  it("accumulates multiple files and directories across navigation and deduplicates repeated additions", async () => {
    await show();
    await userEvent.click(screen.getByRole("button", { name: "Add two files" }));
    await screen.findByText("Trips/photo.jpg");
    await userEvent.click(screen.getByRole("button", { name: "Add another directory" }));
    await userEvent.click(screen.getByRole("button", { name: "Add two files" }));
    expect(await screen.findByText("Selected · 3")).toBeInTheDocument();
    await configure();
    await waitFor(() => expect(screen.getByRole("button", { name: "Prepare archive" })).toBeEnabled());
    await userEvent.click(await screen.findByRole("button", { name: "Prepare archive" }));
    expect(await screen.findByText("Job 42")).toBeInTheDocument();
    expect(archiveCreate).toHaveBeenCalledWith(
      expect.objectContaining({
        spec: expect.objectContaining({
          selections: [
            { target: { oneofKind: "library", library: { fileId: 7n } }, scope: FileScope.ALL },
            { target: { oneofKind: "library", library: { fileId: 8n } }, scope: FileScope.ALL },
            { target: { oneofKind: "library", library: { fileId: 9n } }, scope: FileScope.ALL },
          ],
        }),
      }),
    );
  });
  it("preserves selections when leaving and returning to creation", async () => {
    const page = await show();
    await userEvent.click(screen.getByRole("button", { name: "Add two files" }));
    await screen.findByText("Selected · 2");
    page.unmount();
    await show();
    expect(screen.getByText("Selected · 2")).toBeInTheDocument();
    expect(screen.getByText("Trips/notes.md")).toBeInTheDocument();
  });
  it("starts from the latest Archive's options but not its selections", async () => {
    latest.mockReturnValue(
      call({
        request: CreateArchiveJobRequest.create({
          priority: 9n,
          spec: ArchiveJobSpec.create({
            selections: [FileSelection.create({ target: { oneofKind: "library", library: { fileId: 99n } }, scope: FileScope.ALL })],
            writeSignatureCache: false,
            targetMediaCount: 2,
          }),
          previewPolicy: PreviewPolicy.REGENERATE_ALL,
          forceRehash: true,
        }),
      }),
    );
    await show();
    expect(latest).toHaveBeenCalledExactlyOnceWith({ id: 0n, latest: true }, expect.objectContaining({ abort: expect.any(AbortSignal) }));
    expect(screen.getByText("Selected · 0")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Add two files" }));
    await screen.findByText("Selected · 2");
    await configure();
    expect(screen.getByRole("textbox", { name: "Target Media count" })).toHaveValue("2");
    expect(screen.getByRole("combobox", { name: "Previews" })).toHaveTextContent("Regenerate all");
    await userEvent.click(screen.getByRole("button", { name: /^Advanced Preview/ }));
    expect(screen.getByRole("checkbox", { name: "Recheck source hashes for previews" })).toBeChecked();
    await userEvent.click(screen.getByRole("button", { name: /^Advanced No signature cache/ }));
    expect(screen.getByRole("checkbox", { name: "Write signature cache" })).not.toBeChecked();
    await waitFor(() => expect(screen.getByRole("button", { name: "Prepare archive" })).toBeEnabled());
    await userEvent.click(screen.getByRole("button", { name: "Prepare archive" }));
    await screen.findByText("Job 42");
    expect(archiveCreate).toHaveBeenCalledExactlyOnceWith(
      expect.objectContaining({
        priority: 1n,
        spec: expect.objectContaining({ selections: expect.any(Array), writeSignatureCache: false, targetMediaCount: 2 }),
        previewPolicy: PreviewPolicy.REGENERATE_ALL,
        forceRehash: true,
      }),
    );
    expect(archiveCreate.mock.calls[0][0].spec.selections).toHaveLength(2);
  });
  it("starts from the built-in options when the latest Archive cannot be read", async () => {
    latest.mockImplementation(() => ({ response: Promise.reject(new Error("Offline")) }));
    await show();
    await userEvent.click(screen.getByRole("button", { name: "Add two files" }));
    await screen.findByText("Selected · 2");
    await configure();
    expect(screen.queryByText("Offline")).not.toBeInTheDocument();
    expect(screen.getByRole("textbox", { name: "Target Media count" })).toHaveValue("");
    expect(screen.getByRole("combobox", { name: "Previews" })).toHaveTextContent("Don’t generate");
    await userEvent.click(screen.getByRole("button", { name: "Advanced" }));
    expect(screen.getByRole("checkbox", { name: "Write signature cache" })).toBeChecked();
  });
  it("writes the signature cache by default and submits the changed choice without writing browser storage", async () => {
    await show();
    await userEvent.click(screen.getByRole("button", { name: "Add two files" }));
    await screen.findByText("Selected · 2");
    await configure();
    await userEvent.click(screen.getByRole("button", { name: "Advanced" }));
    const cache = screen.getByRole("checkbox", { name: "Write signature cache" });
    expect(cache).toBeChecked();
    await userEvent.click(cache);
    expect(screen.getByRole("button", { name: /^Advanced/ })).toHaveTextContent("No signature cache");
    await waitFor(() => expect(screen.getByRole("button", { name: "Prepare archive" })).toBeEnabled());
    await userEvent.click(screen.getByRole("button", { name: "Prepare archive" }));
    await screen.findByText("Job 42");
    expect(archiveCreate).toHaveBeenCalledWith(expect.objectContaining({ spec: expect.objectContaining({ writeSignatureCache: false }) }));
    expect(localStorage.getItem("archive:last-options")).toBeNull();
  });
  it("starts the target Media count off, validates it and submits the entered value", async () => {
    await show();
    await userEvent.click(screen.getByRole("button", { name: "Add two files" }));
    await screen.findByText("Selected · 2");
    await configure();
    const target = screen.getByRole("textbox", { name: "Target Media count" });
    expect(target).toHaveValue("");
    expect(screen.getByText(/Files whose current content is not confirmed are archived normally/)).toBeInTheDocument();

    // An invalid value blocks creation; a valid one is submitted.
    await userEvent.type(target, "0");
    expect(screen.getByText("Enter a whole number of at least 1, or leave it empty.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Prepare archive" })).toBeDisabled();
    await userEvent.clear(target);
    await userEvent.type(target, "2");
    expect(screen.queryByText(/already reach/)).not.toBeInTheDocument();
    await waitFor(() => expect(screen.getByRole("button", { name: "Prepare archive" })).toBeEnabled());
    await userEvent.click(screen.getByRole("button", { name: "Prepare archive" }));
    await screen.findByText("Job 42");
    expect(archiveCreate).toHaveBeenCalledWith(expect.objectContaining({ spec: expect.objectContaining({ targetMediaCount: 2 }) }));
    expect(localStorage.getItem("archive:last-options")).toBeNull();
  });
  it("uses one Preview policy and never rehashes when Preview is disabled", async () => {
    await show();
    await userEvent.click(screen.getByRole("button", { name: "Add two files" }));
    await screen.findByText("Selected · 2");
    await configure();
    expect(screen.queryByRole("checkbox", { name: "Recheck source hashes for previews" })).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("combobox", { name: "Previews" }));
    await userEvent.click(screen.getByRole("option", { name: "Regenerate all" }));
    await userEvent.click(screen.getByRole("button", { name: "Advanced Preview" }));
    expect(screen.getByRole("checkbox", { name: "Recheck source hashes for previews" })).toBeInTheDocument();
    await userEvent.click(screen.getByRole("checkbox", { name: "Recheck source hashes for previews" }));
    await userEvent.click(screen.getByRole("combobox", { name: "Previews" }));
    await userEvent.click(screen.getByRole("option", { name: "Don’t generate" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Prepare archive" })).toBeEnabled());
    await userEvent.click(await screen.findByRole("button", { name: "Prepare archive" }));
    await waitFor(() => expect(archiveCreate).toHaveBeenCalledWith(expect.objectContaining({ previewPolicy: PreviewPolicy.NONE, forceRehash: false })));
    expect(archiveCreate).toHaveBeenCalledWith(expect.objectContaining({ spec: expect.objectContaining({ writeSignatureCache: true }) }));
  });
  it("only checks generation for an open dialog and preserves an unavailable requested policy", async () => {
    await show();
    expect(capabilities).not.toHaveBeenCalled();
    expect(previewSettings).not.toHaveBeenCalled();
    await userEvent.click(screen.getByRole("button", { name: "Add two files" }));
    await screen.findByText("Selected · 2");
    await configure();
    await userEvent.click(screen.getByRole("combobox", { name: "Previews" }));
    await userEvent.click(screen.getByRole("option", { name: "Regenerate all" }));
    await userEvent.click(within(screen.getByRole("dialog", { name: "Archive" })).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    capabilities.mockReturnValue(call({ available: false, reason: "Helper not installed" }));
    await configure();
    await screen.findByText(/Helper not installed/);
    expect(screen.getByRole("combobox", { name: "Previews" })).toHaveTextContent("Regenerate all");
    expect(screen.getByRole("button", { name: "Prepare archive" })).toBeDisabled();
    expect(archiveCreate).not.toHaveBeenCalled();
    await userEvent.click(screen.getByRole("combobox", { name: "Previews" }));
    await userEvent.click(screen.getByRole("option", { name: "Don’t generate" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Prepare archive" })).toBeEnabled());
    await userEvent.click(screen.getByRole("button", { name: "Prepare archive" }));
    await waitFor(() => expect(archiveCreate).toHaveBeenCalledWith(expect.objectContaining({ previewPolicy: PreviewPolicy.NONE, forceRehash: false })));
  });
  it("opens configuration without creating a Job and keeps the list and options after Cancel", async () => {
    await show();
    expect(screen.queryByRole("heading", { name: /New archive/i })).not.toBeInTheDocument();
    expect(screen.queryByRole("link", { name: "Locations" })).not.toBeInTheDocument();
    expect(screen.queryByRole("combobox", { name: "Previews" })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Archive…" })).toBeDisabled();
    await userEvent.click(screen.getByRole("button", { name: "Add two files" }));
    await screen.findByText("Selected · 2");
    await configure();
    const dialog = screen.getByRole("dialog", { name: "Archive" });
    expect(archiveCreate).not.toHaveBeenCalled();
    await userEvent.click(within(dialog).getByRole("combobox", { name: "Previews" }));
    await userEvent.click(screen.getByRole("option", { name: "Regenerate all" }));
    await userEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(screen.getByText("Selected · 2")).toBeInTheDocument();
    expect(screen.queryByRole("combobox", { name: "Previews" })).not.toBeInTheDocument();
    await configure();
    expect(screen.getByRole("combobox", { name: "Previews" })).toHaveTextContent("Regenerate all");
    expect(archiveCreate).not.toHaveBeenCalled();
    await waitFor(() => expect(screen.getByRole("button", { name: "Prepare archive" })).toBeEnabled());
    await userEvent.click(screen.getByRole("button", { name: "Prepare archive" }));
    await waitFor(() => expect(archiveCreate).toHaveBeenCalledWith(expect.objectContaining({ previewPolicy: PreviewPolicy.REGENERATE_ALL })));
  });
  it("keeps creation failures in the modal and allows only its final action to submit", async () => {
    archiveCreate.mockImplementationOnce(() => ({ response: Promise.reject(new Error("Archive is busy")) }));
    await show();
    await userEvent.click(screen.getByRole("button", { name: "Add two files" }));
    await screen.findByText("Selected · 2");
    await configure();
    expect(archiveCreate).not.toHaveBeenCalled();
    await waitFor(() => expect(screen.getByRole("button", { name: "Prepare archive" })).toBeEnabled());
    await userEvent.click(screen.getByRole("button", { name: "Prepare archive" }));
    const dialog = screen.getByRole("dialog", { name: "Archive" });
    expect(await within(dialog).findByRole("alert")).toHaveTextContent("Archive is busy");
    expect(archiveCreate).toHaveBeenCalledOnce();
    expect(sessionStorage.getItem("job-selection:archive")).toContain("photo.jpg");
    await userEvent.click(within(dialog).getByRole("button", { name: "Prepare archive" }));
    expect(await screen.findByText("Job 42")).toBeInTheDocument();
    expect(archiveCreate).toHaveBeenCalledTimes(2);
  });
  it("does not dismiss or submit again while preparation is running", async () => {
    let finish!: (value: { job: { id: bigint } }) => void;
    archiveCreate.mockImplementationOnce(() => ({
      response: new Promise<{ job: { id: bigint } }>((resolve) => {
        finish = resolve;
      }),
    }));
    await show();
    await userEvent.click(screen.getByRole("button", { name: "Add two files" }));
    await screen.findByText("Selected · 2");
    await configure();
    await waitFor(() => expect(screen.getByRole("button", { name: "Prepare archive" })).toBeEnabled());
    await userEvent.click(screen.getByRole("button", { name: "Prepare archive" }));
    expect(screen.getByRole("button", { name: "Cancel" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Preparing…" })).toBeDisabled();
    await userEvent.keyboard("{Escape}");
    expect(screen.getByRole("dialog", { name: "Archive" })).toBeInTheDocument();
    expect(archiveCreate).toHaveBeenCalledOnce();
    finish({ job: { id: 42n } });
    expect(await screen.findByText("Job 42")).toBeInTheDocument();
  });
  it("preserves selections added by another view during successful preparation", async () => {
    let finish!: (value: { job: { id: bigint } }) => void;
    archiveCreate.mockReturnValueOnce({ response: new Promise((resolve) => (finish = resolve)) });
    const store = createAppStore();
    await show(store);
    await userEvent.click(screen.getByRole("button", { name: "Add two files" }));
    await configure();
    await waitFor(() => expect(screen.getByRole("button", { name: "Prepare archive" })).toBeEnabled());
    await userEvent.click(screen.getByRole("button", { name: "Prepare archive" }));
    act(() => {
      addSelectionEntries(store, "archive", [
        {
          key: "other-view",
          name: "later.txt",
          path: "later.txt",
          selection: FileSelection.create({ target: { oneofKind: "library", library: { fileId: 99n } }, scope: FileScope.ALL }),
        },
      ]);
    });
    finish({ job: { id: 42n } });
    expect(await screen.findByText("Job 42")).toBeInTheDocument();
    expect(store.getState().selections.archive.entries).toHaveLength(3);
    expect(sessionStorage.getItem("job-selection:archive")).toContain("later.txt");
    expect(archiveCreate).toHaveBeenCalledOnce();
  });
  it("navigates after successful preparation even when persistence removal fails", async () => {
    const store = createAppStore();
    await show(store);
    await userEvent.click(screen.getByRole("button", { name: "Add two files" }));
    await configure();
    await waitFor(() => expect(screen.getByRole("button", { name: "Prepare archive" })).toBeEnabled());
    const remove = vi.spyOn(Storage.prototype, "removeItem").mockImplementation(() => {
      throw new Error("Storage denied");
    });
    try {
      await userEvent.click(screen.getByRole("button", { name: "Prepare archive" }));
      expect(await screen.findByText("Job 42")).toBeInTheDocument();
      expect(store.getState().selections.archive.entries).toEqual([]);
      expect(archiveCreate).toHaveBeenCalledOnce();
    } finally {
      remove.mockRestore();
    }
  });
});
