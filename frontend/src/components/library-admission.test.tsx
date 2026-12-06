import { act, renderHook, waitFor } from "@testing-library/react";
import { beforeEach, expect, it, vi } from "vitest";
import { useLibraryAdmission } from "./library-admission";

const { importPositions, success, info, error, dismiss } = vi.hoisted(() => ({
  importPositions: vi.fn(),
  success: vi.fn(),
  info: vi.fn(() => "pending"),
  error: vi.fn(),
  dismiss: vi.fn(),
}));
vi.mock("@/api", () => ({ filesCli: { importPositions } }));
vi.mock("react-toastify", () => ({ toast: { success, info, error, dismiss } }));

beforeEach(() => {
  vi.resetAllMocks();
  info.mockReturnValue("pending");
  importPositions.mockReturnValue({ response: Promise.resolve({}) });
});

it("shows a pending notice while the write runs, then names the destination folder without counts", async () => {
  let complete!: (reply: unknown) => void;
  importPositions.mockReturnValueOnce({ response: new Promise((resolve) => (complete = resolve)) });
  const { result } = renderHook(() => useLibraryAdmission());
  let done!: Promise<void>;
  act(() => {
    done = result.current({ positionIds: [], mediaId: 7n }, "identity-7");
  });
  expect(info).toHaveBeenCalledExactlyOnceWith("Adding to Library…", expect.objectContaining({ autoClose: false }));
  // A write the server accepted carries no abort signal, so a closed page cannot interrupt it.
  expect(importPositions).toHaveBeenCalledExactlyOnceWith({ positionIds: [], mediaId: 7n });
  expect(success).not.toHaveBeenCalled();
  await act(async () => {
    complete({ fileCount: 2n, mergedCount: 1n });
    await done;
  });
  expect(dismiss).toHaveBeenCalledExactlyOnceWith("pending");
  expect(success).toHaveBeenCalledExactlyOnceWith("Added to Library in Unforged/identity-7");
  expect(error).not.toHaveBeenCalled();
});

it("reports a failure and allows another admission afterwards", async () => {
  importPositions.mockReturnValueOnce({ response: Promise.reject(new Error("Library offline")) });
  const { result } = renderHook(() => useLibraryAdmission());
  await act(() => result.current({ positionIds: [3n] }, "identity-7"));
  expect(error).toHaveBeenCalledExactlyOnceWith("Library offline");
  expect(success).not.toHaveBeenCalled();
  expect(dismiss).toHaveBeenCalledExactlyOnceWith("pending");
  await act(() => result.current({ positionIds: [3n] }, "identity-7"));
  await waitFor(() => expect(success).toHaveBeenCalledOnce());
});

it("answers a second request while one is pending with a notice and no second write", async () => {
  let complete!: (reply: unknown) => void;
  importPositions.mockReturnValueOnce({ response: new Promise((resolve) => (complete = resolve)) });
  const { result } = renderHook(() => useLibraryAdmission());
  let first!: Promise<void>;
  act(() => {
    first = result.current({ positionIds: [], mediaId: 7n }, "identity-7");
  });
  await act(() => result.current({ positionIds: [], mediaId: 8n }, "TAPE02"));
  expect(importPositions).toHaveBeenCalledOnce();
  await act(async () => {
    complete({});
    await first;
  });
});

it("says there is nothing to add when no File was created or merged", async () => {
  importPositions.mockReturnValueOnce({ response: Promise.resolve({ fileCount: 0n, mergedCount: 0n, skippedFileCount: 4n }) });
  const { result } = renderHook(() => useLibraryAdmission());
  await act(() => result.current({ positionIds: [3n] }, "identity-7"));
  expect(info).toHaveBeenLastCalledWith("Nothing to add: the selection has no recorded content.");
  expect(success).not.toHaveBeenCalled();
  expect(dismiss).toHaveBeenCalledExactlyOnceWith("pending");
});
