import { PreviewSettings } from "@/entity";
import type { PropsWithChildren, ReactNode } from "react";
import { act, screen, waitFor, within } from "@testing-library/react";
import { render } from "@/state/test-render";
import { createAppStore, type AppStore } from "@/state/store";
import { addSelectionEntries } from "@/state/selections";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Navigate, Routes, Route, useParams } from "react-router";
import { beforeEach, describe, expect, it, vi } from "vitest";
import {
  ArchiveJobSpec,
  CreateArchiveJobRequest,
  File,
  FileScope,
  FileOperationKind,
  FileKind,
  EntryKind,
  SelectionInspectionResult,
  PreviewPolicy,
  FileSelection,
} from "@/entity";

const { archiveCreate, latest, parents, inspect, capabilities, previewSettings } = vi.hoisted(() => ({
  archiveCreate: vi.fn(),
  latest: vi.fn(),
  parents: vi.fn(),
  inspect: vi.fn(),
  capabilities: vi.fn(),
  previewSettings: vi.fn(),
}));
vi.mock("@/api", async (original) => ({
  ...(await original<typeof import("@/api")>()),
  archiveJobCli: {
    create: archiveCreate,
    getCreation: latest,
    estimate: (...args: unknown[]) => ({ response: inspect(...args).response.then((result: unknown) => ({ result })) }),
  },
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
const show = async (store?: AppStore) => {
  const page = render(
    <MemoryRouter initialEntries={["/archive"]}>
      <Routes>
        <Route path="/archive" element={<ArchiveBrowser />} />
        <Route path="/jobs/:id" element={<Destination />} />
      </Routes>
    </MemoryRouter>,
    { store },
  );
  await settled();
  return page;
};
const configure = () => userEvent.click(screen.getByRole("button", { name: "Archive…" }));
beforeEach(() => {
  capabilities.mockReturnValue(call({ available: true }));
  previewSettings.mockReturnValue(call({ value: { value: { oneofKind: "preview", preview: PreviewSettings.create({ enabled: true }) } } }));
  vi.clearAllMocks();
  inspect.mockImplementation(({ selections }: { selections: FileSelection[] }) =>
    call(SelectionInspectionResult.create({ selections, fileCount: BigInt(selections.length), totalBytes: 100n })),
  );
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
    await waitFor(() => expect(screen.getByRole("button", { name: "Prepare archive" })).toBeEnabled());
    expect(inspect).toHaveBeenCalledOnce();
    expect(archiveCreate).not.toHaveBeenCalled();
  });
  it("reports unknown sizes separately from signatures and ignores an obsolete estimate", async () => {
    let resolve!: (result: SelectionInspectionResult) => void;
    inspect.mockImplementationOnce(() => ({
      response: new Promise<SelectionInspectionResult>((done) => {
        resolve = done;
      }),
    }));
    inspect.mockImplementation(({ selections }: { selections: FileSelection[] }) =>
      call(SelectionInspectionResult.create({ selections, fileCount: 3n, totalBytes: 10n, unknownSizeFileCount: 1n })),
    );
    await show();
    await userEvent.click(screen.getByRole("button", { name: "Add two files" }));
    await waitFor(() => expect(inspect).toHaveBeenCalledOnce());
    await userEvent.click(screen.getByRole("button", { name: "Add another directory" }));
    resolve(SelectionInspectionResult.create({ fileCount: 99n, missingOriginalCount: 99n }));
    await configure();
    expect(await screen.findByText(/3 files · 10 B known · 1 sizes unknown/)).toBeInTheDocument();
    expect(screen.queryByText(/99 files have no usable/)).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Prepare archive" })).toBeEnabled();
  });
  it("allows usable originals but invalidates the review when the selection changes", async () => {
    inspect.mockImplementation(({ selections }: { selections: FileSelection[] }) => call(SelectionInspectionResult.create({ selections, fileCount: 2n })));
    await show();
    await userEvent.click(screen.getByRole("button", { name: "Add two files" }));
    await screen.findByText("Selected · 2");
    await configure();
    await waitFor(() => expect(screen.getByRole("button", { name: "Prepare archive" })).toBeEnabled());
    await userEvent.click(screen.getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    await userEvent.click(screen.getAllByRole("button", { name: "Remove" })[0]);
    await configure();
    expect(screen.getByRole("button", { name: "Prepare archive" })).toBeDisabled();
  });
  it("reports skipped originals while preparing the eligible files in a directory", async () => {
    inspect.mockReturnValue(call(SelectionInspectionResult.create({ fileCount: 3n, missingOriginalCount: 1n })));
    await show();
    await userEvent.click(screen.getByRole("button", { name: "Add another directory" }));
    await screen.findByText("Selected · 1");
    await configure();
    expect(await screen.findByText(/1 file has no linked original and will be skipped/)).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Prepare archive" }));
    expect(archiveCreate).toHaveBeenCalledOnce();
  });
  it("does not prepare a directory when every file lacks an original", async () => {
    inspect.mockReturnValue(call(SelectionInspectionResult.create({ fileCount: 0n, missingOriginalCount: 2n })));
    await show();
    await userEvent.click(screen.getByRole("button", { name: "Add another directory" }));
    await configure();
    expect(await screen.findByText(/2 files have no linked original and will be skipped/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Prepare archive" })).toBeDisabled();
    expect(archiveCreate).not.toHaveBeenCalled();
  });
  it("keeps the selection summary compact without hiding paths or warnings", async () => {
    inspect.mockReturnValue(
      call(
        SelectionInspectionResult.create({
          fileCount: 22n,
          totalBytes: 100n,
          unknownSizeFileCount: 1n,
          missingOriginalCount: 1n,
        }),
      ),
    );
    await show();
    expect(screen.queryByText(/Drag files or folders here/)).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Add two files" }));
    await configure();
    expect(await screen.findByText(/22 files · 100 B known · 1 sizes unknown/)).toBeInTheDocument();
    expect(screen.getByRole("alert")).toHaveTextContent("1 file has no linked original and will be skipped");
    expect(screen.getByText("Trips/photo.jpg")).toBeInTheDocument();
    expect(screen.getByText("Trips/notes.md")).toBeInTheDocument();
    expect(screen.queryByText(/Output paths|Estimate only|hashed during preparation/)).not.toBeInTheDocument();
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
  it("starts the target Media count off, reviews its skips and submits the entered value", async () => {
    inspect.mockImplementation(({ selections, targetMediaCount }: { selections: FileSelection[]; targetMediaCount?: number }) =>
      call(
        SelectionInspectionResult.create({
          selections,
          fileCount: BigInt(selections.length),
          totalBytes: 100n,
          skippedTargetReachedCount: targetMediaCount === undefined ? undefined : 1n,
        }),
      ),
    );
    await show();
    await userEvent.click(screen.getByRole("button", { name: "Add two files" }));
    await screen.findByText("Selected · 2");
    await configure();
    const target = screen.getByRole("textbox", { name: "Target Media count" });
    expect(target).toHaveValue("");
    expect(screen.getByText(/Files whose current content is not confirmed are archived normally/)).toBeInTheDocument();

    // An invalid value blocks preparation; a valid one is reviewed with its skip count.
    await userEvent.type(target, "0");
    expect(screen.getByText("Enter a whole number of at least 1, or leave it empty.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Prepare archive" })).toBeDisabled();
    await userEvent.clear(target);
    await userEvent.type(target, "2");
    expect(await screen.findByText(/Target Media count 2: 1 file already reaches it/)).toBeInTheDocument();
    expect(inspect).toHaveBeenLastCalledWith(expect.objectContaining({ targetMediaCount: 2 }));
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
    expect(screen.getByText(/Reads source files again to identify previews before copying/)).toBeVisible();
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
  it("shows an estimate failure inside configuration and retries without creating a Job", async () => {
    inspect.mockImplementationOnce(() => ({ response: Promise.reject(new Error("Could not inspect originals")) }));
    await show();
    await userEvent.click(screen.getByRole("button", { name: "Add two files" }));
    await screen.findByText("Selected · 2");
    await configure();
    expect(await within(screen.getByRole("dialog", { name: "Archive" })).findByRole("alert")).toHaveTextContent("Could not inspect originals");
    expect(screen.getByRole("button", { name: "Prepare archive" })).toBeDisabled();
    await userEvent.click(screen.getByRole("button", { name: "Retry estimate" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Prepare archive" })).toBeEnabled());
    expect(archiveCreate).not.toHaveBeenCalled();
  });
});
