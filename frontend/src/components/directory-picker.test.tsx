import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, it, vi } from "vitest";
import { EntryKind, FileOperationKind, FileScope, FilesEntry, FilesInclude, ListFilesResponse, type ListFilesRequest } from "@/entity";
import { DirectoryPicker, listLocationDirectories } from "./directory-picker";
import { streamListing } from "@/test/files-fixture";

const { list, collect } = vi.hoisted(() => ({ list: vi.fn(), collect: vi.fn() }));
vi.mock("@/api", () => ({ filesCli: { list, collect } }));
const entry = (path: string, locationId = 1n) =>
  FilesEntry.create({
    name: path.split("/").at(-1),
    path,
    kind: EntryKind.DIRECTORY,
    operations: [FileOperationKind.MKDIR],
    reference: { target: { oneofKind: "location", location: { locationId, path } } },
  });
const page = (path = "", children = ["child"], total = 0n, locationId = 1n) =>
  ListFilesResponse.create({
    directory: entry(path, locationId),
    entries: children.map((name) => entry([path, name].filter(Boolean).join("/"), locationId)),
    totalEntryCount: total,
    breadcrumbs: [
      entry("", locationId),
      ...path
        .split("/")
        .filter(Boolean)
        .map((_, i, parts) => entry(parts.slice(0, i + 1).join("/"), locationId)),
    ],
  });
const request = (path: string, locationId = 1n) =>
  expect.objectContaining({
    directory: expect.objectContaining({ target: { oneofKind: "location", location: expect.objectContaining({ locationId, path }) } }),
  });
const stream = (...batches: ListFilesResponse[]) => ({
  responses: (async function* () {
    for (const batch of batches) yield batch;
  })(),
});
beforeEach(() => {
  vi.resetAllMocks();
  list.mockImplementation(({ directory }: ListFilesRequest) => {
    const target = directory!.target;
    if (target.oneofKind !== "location") throw new Error("Expected Location");
    return stream(page(target.location.path, ["child"], 1n, target.location.locationId));
  });
});

it.each(["", "photos"])("reads one directory-only page and does not reload its current breadcrumb at %j", async (initialPath) => {
  render(<DirectoryPicker locationID={1n} initialPath={initialPath} rootName="Restored files" onChoose={vi.fn()} onClose={vi.fn()} />);
  await screen.findByRole("button", { name: "child" });
  await userEvent.click(screen.getByRole("button", { name: initialPath || "Restored files" }));
  expect(screen.getByRole("button", { name: "Choose" })).toBeEnabled();
  expect(screen.queryByRole("progressbar")).not.toBeInTheDocument();
  expect(list).toHaveBeenCalledExactlyOnceWith(
    expect.objectContaining({
      scope: FileScope.ALL,
      batchSize: 500,
      include: [FilesInclude.NAVIGATION, FilesInclude.OPERATIONS],
    }),
    expect.objectContaining({ abort: expect.any(AbortSignal) }),
  );
  expect(collect).not.toHaveBeenCalled();
});

it("reloads the directory after a failed read", async () => {
  list.mockImplementationOnce(() => streamListing(Promise.reject(new Error("Directory changed"))));
  render(<DirectoryPicker locationID={1n} onChoose={vi.fn()} onClose={vi.fn()} />);
  expect(await screen.findByText("Directory changed")).toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Choose" })).toBeDisabled();
  await userEvent.click(screen.getByRole("button", { name: "Retry" }));
  await screen.findByRole("button", { name: "child" });
  // A directory read carries no cursor to rewind to.
  expect(list).toHaveBeenLastCalledWith(expect.objectContaining({ batchSize: 500 }), expect.objectContaining({ abort: expect.any(AbortSignal) }));
});

it("shows individual failures without preventing valid directory navigation or choosing the parent", async () => {
  const reply = page("", ["child"], 3n);
  reply.entries.push(
    FilesEntry.create({ name: "unreadable", path: "unreadable", error: "Permission denied" }),
    FilesEntry.create({ name: "bad\\xff", path: "bad\\xff", error: "Unsupported filename: invalid UTF-8" }),
  );
  list.mockReturnValueOnce(stream(reply));
  render(<DirectoryPicker locationID={1n} onChoose={vi.fn()} onClose={vi.fn()} />);
  expect(await screen.findByText("Permission denied")).toBeInTheDocument();
  expect(screen.getByText("Unsupported filename: invalid UTF-8")).toBeInTheDocument();
  expect(screen.getByRole("button", { name: "unreadable Permission denied" })).toHaveAttribute("aria-disabled", "true");
  expect(screen.getByRole("button", { name: "Choose" })).toBeEnabled();
  await userEvent.dblClick(screen.getByRole("button", { name: "child" }));
  await waitFor(() => expect(list).toHaveBeenCalledTimes(2));
  expect(list).toHaveBeenLastCalledWith(request("child"), expect.objectContaining({ abort: expect.any(AbortSignal) }));
});

it("clears old rows under a failed child navigation and retries that directory", async () => {
  list.mockReturnValueOnce(stream(page("", ["photos"], 1n)));
  list.mockImplementationOnce(() => streamListing(Promise.reject(new Error("Directory unavailable"))));
  render(<DirectoryPicker locationID={1n} onChoose={vi.fn()} onClose={vi.fn()} />);
  await userEvent.dblClick(await screen.findByRole("button", { name: "photos" }));
  await screen.findByText("Directory unavailable");
  expect(within(screen.getByRole("list", { name: "Directories" })).queryByRole("button", { name: "photos" })).not.toBeInTheDocument();
  await userEvent.click(screen.getByRole("button", { name: "Retry" }));
  await screen.findByRole("button", { name: "child" });
  expect(list).toHaveBeenLastCalledWith(request("photos"), expect.objectContaining({ abort: expect.any(AbortSignal) }));
});

it("ignores an old response and resets the path after switching locations", async () => {
  let resolveOld!: (value: ListFilesResponse) => void;
  list.mockReturnValueOnce(
    streamListing(
      new Promise<ListFilesResponse>((resolve) => {
        resolveOld = resolve;
      }),
    ),
  );
  const props = { onChoose: vi.fn(), onClose: vi.fn() };
  const { rerender } = render(<DirectoryPicker locationID={1n} initialPath="photos" {...props} />);
  const signal = list.mock.calls[0][1].abort as AbortSignal;
  rerender(<DirectoryPicker locationID={2n} {...props} />);
  expect(signal.aborted).toBe(true);
  await screen.findByRole("button", { name: "child" });
  await act(async () => resolveOld(page("photos", ["stale"], 1n)));
  expect(screen.queryByRole("button", { name: "stale" })).not.toBeInTheDocument();
  expect(list).toHaveBeenLastCalledWith(request("", 2n), expect.objectContaining({ abort: expect.any(AbortSignal) }));
});

it("chooses the current directory and delegates explicit folder creation", async () => {
  const onChoose = vi.fn(),
    onNewDirectory = vi.fn();
  render(<DirectoryPicker locationID={1n} initialPath="photos" onNewDirectory={onNewDirectory} onChoose={onChoose} onClose={vi.fn()} />);
  await waitFor(() => expect(screen.getByRole("button", { name: "Choose" })).toBeEnabled());
  await userEvent.click(screen.getByRole("button", { name: "New folder" }));
  await userEvent.click(screen.getByRole("button", { name: "Choose" }));
  expect(onNewDirectory).toHaveBeenCalledWith("photos");
  expect(onChoose).toHaveBeenCalledWith("photos", "photos");
  expect(list).toHaveBeenLastCalledWith(request("photos"), expect.objectContaining({ abort: expect.any(AbortSignal) }));
});

it.each([
  ["missing directory", undefined],
  ["no write capability", FilesEntry.create({ ...entry(""), operations: [] })],
  ["non-directory", FilesEntry.create({ ...entry(""), kind: EntryKind.FILE })],
])("does not choose or create within a %s", async (_, directory) => {
  list.mockReturnValue(stream({ ...page(), directory }));
  render(<DirectoryPicker locationID={1n} onNewDirectory={vi.fn()} onChoose={vi.fn()} onClose={vi.fn()} />);
  await screen.findByText("This directory cannot be used as a restore destination.");
  expect(screen.getByRole("button", { name: "Choose" })).toBeDisabled();
  expect(screen.getByRole("button", { name: "New folder" })).toBeDisabled();
  expect(screen.getByRole("button", { name: "child" })).toBeEnabled();
});

it.each(["cancel", "unmount", "replacement"] as const)("stops pulling the old directory stream after %s", async (action) => {
  let complete!: (value: ListFilesResponse) => void;
  const pending = new Promise<ListFilesResponse>((resolve) => {
    complete = resolve;
  });
  const next = vi
    .fn()
    .mockReturnValueOnce(pending.then((value) => ({ value, done: false })))
    .mockResolvedValue({ done: true });
  const close = vi.fn().mockResolvedValue({ done: true });
  list.mockReturnValueOnce({ responses: { [Symbol.asyncIterator]: () => ({ next, return: close }) } });
  const onClose = vi.fn();
  const props = { locationID: 1n, onChoose: vi.fn(), onClose };
  const view = render(<DirectoryPicker {...props} />);
  const signal = list.mock.calls[0][1].abort as AbortSignal;
  expect(next).toHaveBeenCalledOnce();
  if (action === "cancel") await userEvent.click(screen.getByRole("button", { name: "Cancel" }));
  else if (action === "unmount") view.unmount();
  else view.rerender(<DirectoryPicker {...props} initialPath="replacement" />);
  expect(signal.aborted).toBe(true);
  await act(async () => complete(page("", ["stale"])));
  expect(next).toHaveBeenCalledOnce();
  expect(close).toHaveBeenCalledOnce();
  expect(screen.queryByRole("button", { name: "stale" })).not.toBeInTheDocument();
  expect(list).toHaveBeenCalledTimes(action === "replacement" ? 2 : 1);
  if (action === "cancel") expect(onClose).toHaveBeenCalledOnce();
});

it("does not open a stream for an already cancelled directory read", async () => {
  const controller = new AbortController();
  controller.abort();
  await expect(listLocationDirectories(1n, "", controller.signal)).rejects.toMatchObject({ name: "AbortError" });
  expect(list).not.toHaveBeenCalled();
});

it("publishes only the complete stream while retaining the requested projection", async () => {
  list.mockReturnValueOnce(stream(page("", ["first"]), page("", ["second"])));
  const controller = new AbortController();
  const result = await listLocationDirectories(1n, "", controller.signal);
  expect(result.entries.map((entry) => entry.path)).toEqual(["first", "second"]);
  expect(list).toHaveBeenCalledExactlyOnceWith(
    expect.objectContaining({ scope: FileScope.ALL, batchSize: 500, include: [FilesInclude.NAVIGATION, FilesInclude.OPERATIONS] }),
    { abort: controller.signal },
  );
});

const folder = (id: bigint, name: string, mkdir = true) =>
  FilesEntry.create({
    name,
    path: name,
    kind: EntryKind.DIRECTORY,
    operations: mkdir ? [FileOperationKind.MKDIR] : [],
    reference: { target: { oneofKind: "fileId", fileId: id } },
  });
const libraryRoot = folder(0n, "Library");
const libraryPage = (directory: FilesEntry, children: FilesEntry[], chain: FilesEntry[] = []) =>
  ListFilesResponse.create({ directory, entries: children, breadcrumbs: [libraryRoot, ...chain] });

const libraryPages = () => {
  const documents = folder(3n, "Documents");
  const unforged = folder(4n, "Unforged", false);
  const year = folder(9n, "2026");
  const pages = new Map([
    [0n, libraryPage(libraryRoot, [documents, unforged])],
    [3n, libraryPage(documents, [year], [documents])],
    [4n, libraryPage(unforged, [], [unforged])],
    [9n, libraryPage(year, [], [documents, year])],
  ]);
  list.mockImplementation(({ directory }: ListFilesRequest) => {
    const target = directory!.target;
    if (target.oneofKind !== "fileId") throw new Error("Expected a Library folder");
    return stream(pages.get(target.fileId)!);
  });
};
const requestedID = (call: number) => {
  const target = list.mock.calls[call][0].directory.target;
  return target.fileId;
};

it("browses the Library by File ID and chooses a folder with its name", async () => {
  libraryPages();
  const onChoose = vi.fn();
  render(<DirectoryPicker library rootName="Library" onChoose={onChoose} onClose={vi.fn()} />);
  await screen.findByRole("button", { name: "Documents" });
  expect(list).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ scope: FileScope.ALL }), expect.objectContaining({ abort: expect.any(AbortSignal) }));
  expect(requestedID(0)).toBe(0n);
  expect(screen.getByRole("button", { name: "Parent directory" })).toBeDisabled();
  expect(screen.getByRole("button", { name: "Choose" })).toBeEnabled();
  await userEvent.dblClick(screen.getByRole("button", { name: "Documents" }));
  await screen.findByRole("button", { name: "2026" });
  expect(requestedID(1)).toBe(3n);
  expect(screen.getByRole("button", { name: "Choose" })).toBeEnabled();
  await userEvent.click(screen.getByRole("button", { name: "Choose" }));
  expect(onChoose).toHaveBeenCalledExactlyOnceWith("3", "Documents");
  // The parent is the Library root; a folder that takes no entries cannot be chosen.
  await userEvent.click(screen.getByRole("button", { name: "Parent directory" }));
  await screen.findByRole("button", { name: "Unforged" });
  expect(requestedID(2)).toBe(0n);
  await userEvent.dblClick(screen.getByRole("button", { name: "Unforged" }));
  await screen.findByText("Files cannot be moved into this folder.");
  expect(requestedID(3)).toBe(4n);
  expect(screen.getByRole("button", { name: "Choose" })).toBeDisabled();
});

it("cannot choose excluded Library folders or anything below a selected one, yet still navigates", async () => {
  libraryPages();
  const onChoose = vi.fn();
  render(<DirectoryPicker library rootName="Library" initialPath="3" exclude={["3"]} excludeWithin={["3"]} onChoose={onChoose} onClose={vi.fn()} />);
  await screen.findByRole("button", { name: "2026" });
  expect(screen.getByRole("button", { name: "Choose" })).toBeDisabled();
  expect(screen.getByText("These items are already in this folder or include it.")).toBeInTheDocument();
  await userEvent.dblClick(screen.getByRole("button", { name: "2026" }));
  await waitFor(() => expect(requestedID(1)).toBe(9n));
  await waitFor(() => expect(screen.queryByRole("progressbar")).not.toBeInTheDocument());
  expect(screen.getByRole("button", { name: "Choose" })).toBeDisabled();
  await userEvent.click(screen.getByRole("button", { name: "Library" }));
  await screen.findByRole("button", { name: "Documents" });
  expect(screen.getByRole("button", { name: "Choose" })).toBeEnabled();
  await userEvent.click(screen.getByRole("button", { name: "Choose" }));
  expect(onChoose).toHaveBeenCalledExactlyOnceWith("0", "Library");
});

it("does not allow choosing a Library folder that takes no entries", async () => {
  const trash = folder(7n, "Trash", false);
  list.mockReturnValue(stream(libraryPage(trash, [], [trash])));
  render(<DirectoryPicker library initialPath="7" onChoose={vi.fn()} onClose={vi.fn()} />);
  await screen.findByText("Files cannot be moved into this folder.");
  expect(screen.getByRole("button", { name: "Choose" })).toBeDisabled();
});
