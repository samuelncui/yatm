import { act, renderHook, waitFor } from "@testing-library/react";
import type { FileArray } from "@samuelncui/chonky";
import { expect, it, vi } from "vitest";
import { FilesMeasurement, MeasureFilesRequest } from "@/entity";
import { useFilesMeasure } from "./use-files-measure";

const { measure } = vi.hoisted(() => ({ measure: vi.fn() }));
vi.mock("@/api", () => ({ filesCli: { measure } }));

it("applies a measured size to a row loaded after the measurement streamed it", async () => {
  const reference = { target: { oneofKind: "fileId" as const, fileId: 7n } };
  measure.mockReturnValue({
    responses: (async function* () {
      yield { result: { oneofKind: "item", item: FilesMeasurement.create({ reference, knownBytes: 42n, complete: true }) } };
      yield { result: { oneofKind: "summary", summary: FilesMeasurement.create({ knownBytes: 42n, complete: true }) } };
    })(),
  });
  const { result, rerender } = renderHook(({ files }: { files: FileArray }) => useFilesMeasure(files), { initialProps: { files: [] as FileArray } });
  await act(() => result.current.start(MeasureFilesRequest.create()));
  await waitFor(() => expect(result.current.state.running).toBe(false));

  // The row arrives on a later page; pagination does not start another measurement.
  rerender({ files: [{ id: "7", name: "folder", isDir: true, operationReference: reference }] as FileArray });
  expect(result.current.files[0]?.size).toBe(42);
  expect(measure).toHaveBeenCalledOnce();
});

const item = (fileId: bigint) => ({
  result: {
    oneofKind: "item",
    item: FilesMeasurement.create({ reference: { target: { oneofKind: "fileId", fileId } }, knownBytes: fileId, complete: true }),
  },
});

// Many items arrive one at a time and share publications.
const rows = Array.from({ length: 500 }, (_, index) => ({
  id: String(index + 1),
  name: `folder ${index + 1}`,
  isDir: true,
  operationReference: { target: { oneofKind: "fileId", fileId: BigInt(index + 1) } },
})) as FileArray;

const measureRows = () => {
  const published = new Set<FileArray>();
  const hook = renderHook(() => {
    const value = useFilesMeasure(rows);
    published.add(value.files);
    return value;
  });
  return { ...hook, published };
};

it("publishes the items that arrive together once an interval, and the rest at the end", async () => {
  vi.useFakeTimers();
  // Each reply is delivered in an act of its own, so the page renders between two of them.
  let deliver!: (reply: unknown) => void;
  measure.mockReturnValue({
    responses: (async function* () {
      for (;;) {
        const reply = await new Promise((resolve) => (deliver = resolve));
        if (!reply) return;
        yield reply;
      }
    })(),
  });
  const { result, published } = measureRows();
  let running!: Promise<void>;
  await act(async () => {
    running = result.current.start(MeasureFilesRequest.create());
  });
  const arrive = async (from: number, to: number) => {
    for (let id = from; id <= to; id++) await act(async () => deliver(item(BigInt(id))));
  };
  const sizes = () => result.current.files.filter((file) => file?.size !== undefined).length;
  const before = published.size;

  await arrive(1, 200);
  expect(sizes()).toBe(0);
  await act(() => vi.advanceTimersByTimeAsync(250));
  expect(sizes()).toBe(200);
  expect(published.size - before).toBe(1);

  await arrive(201, 500);
  await act(async () => deliver({ result: { oneofKind: "summary", summary: FilesMeasurement.create({ knownBytes: 1n, complete: true }) } }));
  await act(async () => {
    deliver(undefined);
    await running;
  });
  expect(sizes()).toBe(500);
  expect(published.size - before).toBe(2);
  vi.useRealTimers();
});

it.each([
  [
    "a failed stream",
    async function* () {
      yield item(1n);
      throw new Error("disk gone");
    },
  ],
  [
    "a stream that stops before its summary",
    async function* () {
      yield item(1n);
    },
  ],
])("keeps the items received before %s", async (_name, responses) => {
  measure.mockReturnValue({ responses: responses() });
  const { result } = measureRows();
  await act(() => result.current.start(MeasureFilesRequest.create()));

  expect(result.current.state.error).toBeTruthy();
  expect(result.current.files[0]?.size).toBe(1);
});

it("publishes nothing from a canceled measurement", async () => {
  vi.useFakeTimers();
  let finish!: () => void;
  const open = new Promise<void>((resolve) => (finish = resolve));
  measure.mockReturnValue({
    responses: (async function* () {
      yield item(1n);
      await open;
      yield item(2n);
    })(),
  });
  const { result } = measureRows();
  let running!: Promise<void>;
  await act(async () => {
    running = result.current.start(MeasureFilesRequest.create());
  });
  act(() => result.current.cancel());
  await act(async () => {
    finish();
    await running;
    await vi.advanceTimersByTimeAsync(1000);
  });

  expect(result.current.files[0]?.size).toBeUndefined();
  expect(vi.getTimerCount()).toBe(0);
  vi.useRealTimers();
});
