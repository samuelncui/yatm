import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, it, vi } from "vitest";
import { Position, PositionHealth, ScanContentChoice, ScanVanishedChoice } from "@/entity";
import { ResolveDifferencesDialog } from "./resolve-differences-dialog";

const { listPositions, resolveDifferences } = vi.hoisted(() => ({ listPositions: vi.fn(), resolveDifferences: vi.fn() }));
vi.mock("@/api", async (original) => ({
  ...(await original<typeof import("@/api")>()),
  mediaCli: { listPositions, resolveDifferences },
}));
const call = (value: unknown) => ({ response: Promise.resolve(value) });
const changedCopy = Position.create({ id: 1n, path: "a.txt", health: PositionHealth.PENDING_CHANGED });
const goneCopy = Position.create({ id: 2n, path: "b.txt", health: PositionHealth.PENDING_VANISHED });
const all = [PositionHealth.PENDING_CHANGED, PositionHealth.PENDING_VANISHED];

/** Answers a listing from the copies whose health the request asks for, paging by afterPath. */
const serve = (copies: Position[], pageSize = 100) =>
  listPositions.mockImplementation(({ health, limit, afterPath }: { health: PositionHealth[]; limit: bigint; afterPath?: string }) => {
    const matching = copies.filter((copy) => health.includes(copy.health) && (!afterPath || copy.path > afterPath));
    const size = Math.min(Number(limit), pageSize);
    return call({ positions: matching.slice(0, size), hasMore: matching.length > size });
  });
const open = () => {
  const onClose = vi.fn();
  const onResolved = vi.fn();
  render(<ResolveDifferencesDialog mediaID={3n} mediaName="Archive HDD" onClose={onClose} onResolved={onResolved} />);
  return { onClose, onResolved };
};

beforeEach(() => {
  vi.clearAllMocks();
  resolveDifferences.mockReturnValue(call({ positionCount: 2n }));
});

it("probes each kind and shows a choice group only for a kind with pending copies", async () => {
  serve([goneCopy]);
  open();
  expect(await screen.findByRole("radiogroup", { name: "Gone from the Media" })).toBeInTheDocument();
  expect(screen.queryByRole("radiogroup", { name: "Changed content" })).not.toBeInTheDocument();
  expect(listPositions).toHaveBeenCalledWith({ id: 3n, directory: "", health: [PositionHealth.PENDING_CHANGED], limit: 1n });
  expect(listPositions).toHaveBeenCalledWith({ id: 3n, directory: "", health: [PositionHealth.PENDING_VANISHED], limit: 1n });

  // The hidden kind is sent unchosen.
  await userEvent.click(screen.getByRole("radio", { name: "These are my own edits: remove their records" }));
  await userEvent.click(screen.getByRole("button", { name: "Resolve" }));
  expect(resolveDifferences).toHaveBeenCalledWith({ id: 3n, changed: ScanContentChoice.UNSPECIFIED, vanished: ScanVanishedChoice.REMOVE });
});

it("says so when neither kind has pending copies and cannot be submitted", async () => {
  serve([]);
  open();
  expect(await screen.findByText("No pending differences")).toBeInTheDocument();
  expect(screen.queryByRole("radiogroup")).not.toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Resolve" })).toBeDisabled();
});

it("requires a choice, sends both kinds when chosen and reports the resolution", async () => {
  serve([changedCopy, goneCopy]);
  const { onClose, onResolved } = open();
  await screen.findByRole("radiogroup", { name: "Changed content" });
  expect(screen.getByRole("button", { name: "Resolve" })).toBeDisabled();
  await userEvent.click(screen.getByRole("radio", { name: "These are problems: mark them damaged and keep their records" }));
  await userEvent.click(screen.getByRole("radio", { name: "These are problems: mark them missing and keep their records" }));
  await userEvent.click(screen.getByRole("button", { name: "Resolve" }));
  expect(resolveDifferences).toHaveBeenCalledWith({ id: 3n, changed: ScanContentChoice.MARK_DAMAGED, vanished: ScanVanishedChoice.MARK_MISSING });
  await waitFor(() => expect(onResolved).toHaveBeenCalledOnce());
  expect(onClose).toHaveBeenCalledOnce();
});

it("loads the next page from the last path", async () => {
  const copies = ["a", "b", "c"].map((path, index) => Position.create({ id: BigInt(index + 1), path, health: PositionHealth.PENDING_CHANGED }));
  serve(copies, 2);
  open();
  const list = await screen.findByRole("list", { name: "Pending differences" });
  await within(list).findByText("b");
  await userEvent.click(screen.getByRole("button", { name: "Load more" }));
  await within(list).findByText("c");
  expect(listPositions).toHaveBeenLastCalledWith({ id: 3n, directory: "", health: all, limit: 100n, afterPath: "b" });
  expect(screen.queryByRole("button", { name: "Load more" })).not.toBeInTheDocument();
});

it("shows a load failure and retries it", async () => {
  serve([changedCopy]);
  const answer = listPositions.getMockImplementation()!;
  listPositions.mockImplementation((request: { health: PositionHealth[]; limit: bigint }) =>
    request.limit === 100n ? { response: Promise.reject(new Error("Listing unavailable")) } : answer(request),
  );
  open();
  expect(await screen.findByText("Listing unavailable")).toBeInTheDocument();
  listPositions.mockImplementation(answer);
  await userEvent.click(screen.getByRole("button", { name: "Try again" }));
  expect(await screen.findByText("a.txt")).toBeInTheDocument();
  expect(screen.queryByText("Listing unavailable")).not.toBeInTheDocument();
});

it("asks again which kinds are pending when Try again follows a failed probe", async () => {
  serve([changedCopy]);
  const answer = listPositions.getMockImplementation()!;
  listPositions.mockImplementation((request: { health: PositionHealth[]; limit: bigint }) =>
    request.limit === 1n ? { response: Promise.reject(new Error("Probe unavailable")) } : answer(request),
  );
  open();
  expect(await screen.findByText("Probe unavailable")).toBeInTheDocument();
  expect(await screen.findByText("a.txt")).toBeInTheDocument();
  expect(screen.queryByRole("radiogroup")).not.toBeInTheDocument();
  listPositions.mockImplementation(answer);
  await userEvent.click(screen.getByRole("button", { name: "Try again" }));
  expect(await screen.findByRole("radiogroup", { name: "Changed content" })).toBeInTheDocument();
  expect(screen.queryByText("Probe unavailable")).not.toBeInTheDocument();
  // The copies already listed stay listed once.
  expect(screen.getAllByText("a.txt")).toHaveLength(1);
  await userEvent.click(screen.getByRole("radio", { name: "These are my own edits: take the current content" }));
  expect(screen.getByRole("button", { name: "Resolve" })).toBeEnabled();
});

it("keeps a failed probe's error and retry when more copies are loaded, and retries only the probes", async () => {
  const copies = ["a", "b", "c"].map((path, index) => Position.create({ id: BigInt(index + 1), path, health: PositionHealth.PENDING_CHANGED }));
  serve(copies, 2);
  const answer = listPositions.getMockImplementation()!;
  listPositions.mockImplementation((request: { health: PositionHealth[]; limit: bigint }) =>
    request.limit === 1n ? { response: Promise.reject(new Error("Probe unavailable")) } : answer(request),
  );
  const listings = () => listPositions.mock.calls.filter(([request]) => request.limit === 100n).length;
  open();
  expect(await screen.findByText("Probe unavailable")).toBeInTheDocument();
  const list = await screen.findByRole("list", { name: "Pending differences" });
  await within(list).findByText("b");
  await userEvent.click(screen.getByRole("button", { name: "Load more" }));
  await within(list).findByText("c");
  // The listing says nothing about which kinds are pending, so the failure and its retry stay.
  expect(screen.getByText("Probe unavailable")).toBeInTheDocument();
  expect(screen.queryByRole("radiogroup")).not.toBeInTheDocument();

  listPositions.mockImplementation(answer);
  const before = listings();
  await userEvent.click(screen.getByRole("button", { name: "Try again" }));
  expect(await screen.findByRole("radiogroup", { name: "Changed content" })).toBeInTheDocument();
  expect(screen.queryByText("Probe unavailable")).not.toBeInTheDocument();
  // The listing had not failed, so it is not read again.
  expect(listings()).toBe(before);
  expect(within(list).getAllByRole("listitem")).toHaveLength(3);
});

it("ignores a listing that answers after the dialog closed", async () => {
  let finish!: (value: unknown) => void;
  listPositions.mockImplementation(({ limit }: { limit: bigint }) =>
    limit === 100n ? { response: new Promise((resolve) => (finish = resolve)) } : call({ positions: [changedCopy], hasMore: false }),
  );
  const onClose = vi.fn();
  const view = render(<ResolveDifferencesDialog mediaID={3n} mediaName="Archive HDD" onClose={onClose} onResolved={() => {}} />);
  await waitFor(() => expect(finish).toBeDefined());
  view.unmount();
  finish({ positions: [changedCopy], hasMore: false });
  await Promise.resolve();
  expect(screen.queryByText("a.txt")).not.toBeInTheDocument();
});
