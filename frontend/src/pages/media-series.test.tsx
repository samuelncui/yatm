import { act, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes, useLocation } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { MediaKind, MediaSeries, SeriesWriteState } from "@/entity";
import { render } from "@/state/test-render";
import { photosSeries, seriesMember, seriesReply } from "@/test/media-series";

const { listSeries, inspectSeries, createSeries, deleteSeries } = vi.hoisted(() => ({
  listSeries: vi.fn(),
  inspectSeries: vi.fn(),
  createSeries: vi.fn(),
  deleteSeries: vi.fn(),
}));
vi.mock("@/api", () => ({ mediaCli: { listSeries, inspectSeries, createSeries, deleteSeries } }));
import { MediaSeriesBrowser } from "./media-series";

const call = (value: unknown) => ({ response: Promise.resolve(value) });
const CurrentRoute = () => {
  const location = useLocation();
  return <output aria-label="Current route">{location.pathname + location.search}</output>;
};
const show = (path: string) =>
  render(
    <MemoryRouter initialEntries={[path]}>
      <Routes>
        <Route path="/media/series/*" element={<MediaSeriesBrowser />} />
        <Route path="*" element={null} />
      </Routes>
      <CurrentRoute />
    </MemoryRouter>,
  );
const route = () => screen.getByLabelText("Current route");
const closed = MediaSeries.create({ ...photosSeries, id: 4n, name: "Photos 2025", closedAtNs: 1786500000000000000n });

beforeEach(() => {
  vi.resetAllMocks();
  listSeries.mockReturnValue(call({ series: [photosSeries, closed], hasMore: false }));
  inspectSeries.mockReturnValue(call(seriesReply()));
  deleteSeries.mockReturnValue(call({}));
});
afterEach(() => vi.useRealTimers());

describe("Media series list", () => {
  it("reads every page and links each series to its page", async () => {
    listSeries.mockReturnValueOnce(call({ series: [photosSeries], hasMore: true }));
    listSeries.mockReturnValueOnce(call({ series: [closed], hasMore: false }));
    show("/media/series");
    const table = await screen.findByRole("table", { name: "Media series" });
    const row = within(table).getByRole("row", { name: /^Photos 2026/ });
    expect(row).toHaveTextContent("Open");
    expect(row).toHaveTextContent("4+2");
    expect(row).toHaveTextContent("100 GB");
    expect(within(table).getByRole("row", { name: /^Photos 2025/ })).toHaveTextContent("Closed");
    expect(listSeries.mock.calls.map(([request]) => request.beforeId)).toEqual([undefined, 5n]);
    await userEvent.click(within(row).getByRole("link", { name: "Photos 2026" }));
    expect(route()).toHaveTextContent("/media/series/5");
  });

  it("states an empty list and a failed read apart", async () => {
    listSeries.mockReturnValueOnce(call({ series: [], hasMore: false }));
    show("/media/series");
    expect(await screen.findByText(/^No Media series yet\./)).toBeVisible();
    listSeries.mockImplementationOnce(() => ({ response: Promise.reject(new Error("Library offline")) }));
    await userEvent.click(screen.getByRole("button", { name: "Refresh" }));
    expect(await screen.findByText("Library offline")).toBeVisible();
    expect(screen.queryByText(/^No Media series yet\./)).not.toBeInTheDocument();
  });
});

describe("Creating a Media series from the list", () => {
  it("is offered with and without series, and opens the page of the new one", async () => {
    listSeries.mockReturnValueOnce(call({ series: [], hasMore: false }));
    createSeries.mockReturnValue(call({ series: MediaSeries.create({ ...photosSeries, id: 9n, name: "Films" }) }));
    show("/media/series");
    await screen.findByText(/^No Media series yet\./);
    await userEvent.click(screen.getByRole("button", { name: "Create…" }));
    const dialog = screen.getByRole("dialog", { name: "Create Media series" });
    await userEvent.type(within(dialog).getByRole("textbox", { name: "Name" }), "Films");
    await userEvent.type(within(dialog).getByRole("spinbutton", { name: "Estimated capacity of one Media (GiB)" }), "931");
    await userEvent.click(within(dialog).getByRole("button", { name: "Create" }));
    await waitFor(() => expect(route()).toHaveTextContent("/media/series/9"));
    expect(createSeries).toHaveBeenCalledExactlyOnceWith({ name: "Films", k: 4, m: 2, capacityBytes: 931n << 30n });
  });

  it("changes nothing when cancelled", async () => {
    show("/media/series");
    await screen.findByRole("table", { name: "Media series" });
    await userEvent.click(screen.getByRole("button", { name: "Create…" }));
    await userEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(createSeries).not.toHaveBeenCalled();
    expect(route()).toHaveTextContent("/media/series");
  });
});

describe("Media series page", () => {
  it("shows the facts, the scratch in use and the members in order", async () => {
    inspectSeries.mockReturnValue(
      call(
        seriesReply({
          members: [
            seriesMember(1, {}, 2),
            seriesMember(2, { kind: MediaKind.VOLUME, identity: "uuid-2", name: "Shelf disk", lost: true }, 1, 1),
            seriesMember(3, { writeState: SeriesWriteState.WRITING }, 0),
            seriesMember(4, { closing: true, name: "PHT004" }),
          ],
        }),
      ),
    );
    show("/media/series/5");
    expect(await screen.findByRole("heading", { name: "Photos 2026" })).toBeVisible();
    expect(screen.getByText("Open")).toBeVisible();
    const fact = (label: string) => screen.getByText(label, { selector: "dt" }).nextElementSibling;
    expect(fact("Data shards per parity group (k)")).toHaveTextContent("4");
    expect(fact("Parity shards per parity group (m)")).toHaveTextContent("2");
    expect(fact("Shard size")).toHaveTextContent("100 GB");
    expect(fact("Data-shard scratch in use")).toHaveTextContent("300 GB");
    expect(fact("Parity-shard scratch in use")).toHaveTextContent("0 B");
    const rows = within(screen.getByRole("table", { name: "Members" }))
      .getAllByRole("row")
      .slice(1)
      .map((row) =>
        within(row)
          .getAllByRole("cell")
          .map((cell) => cell.textContent),
      );
    expect(rows).toEqual([
      ["1", "Photos tape 1PHT001", "Tape", "Sealed", "2/2", "0"],
      ["2", "Shelf diskuuid-2", "Volume", "Sealed · Lost", "1/2", "1"],
      ["3", "Photos tape 3PHT003", "Tape", "Not sealed", "0/2", "0"],
      ["4", "PHT004", "Tape", "Sealed · Closing Media", "—", "0"],
    ]);
    // Members keep a series from being deleted.
    expect(screen.queryByRole("button", { name: "Delete" })).not.toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Close the series…" })).toHaveAttribute("href", "/archive?close_series=5");
  });

  it("follows a running parity computation and stops when it ends", async () => {
    vi.useFakeTimers();
    const gib = 1n << 30n;
    inspectSeries.mockReturnValue(call(seriesReply({ computation: { group: 2n, doneBytes: 150n * gib, totalBytes: 600n * gib, remainingMs: 4200000n } })));
    show("/media/series/5");
    await act(async () => vi.advanceTimersByTimeAsync(0));
    expect(screen.getByRole("progressbar", { name: "Computing parity" })).toHaveAttribute("aria-valuenow", "25");
    expect(screen.getByText("Parity group 2 · 150 GB of 600 GB · Remaining: About 1:10:00")).toBeVisible();
    inspectSeries.mockReturnValue(call(seriesReply({ computation: { group: 2n, doneBytes: 300n * gib, totalBytes: 600n * gib } })));
    await act(async () => vi.advanceTimersByTimeAsync(2000));
    expect(screen.getByText("Parity group 2 · 300 GB of 600 GB · Remaining: Estimating…")).toBeVisible();
    inspectSeries.mockReturnValue(call(seriesReply()));
    await act(async () => vi.advanceTimersByTimeAsync(2000));
    expect(screen.queryByRole("progressbar", { name: "Computing parity" })).not.toBeInTheDocument();
    const reads = inspectSeries.mock.calls.length;
    await act(async () => vi.advanceTimersByTimeAsync(10000));
    expect(inspectSeries).toHaveBeenCalledTimes(reads);
  });

  it("states a failed computation without polling it", async () => {
    vi.useFakeTimers();
    inspectSeries.mockReturnValue(call(seriesReply({ computation: { group: 2n, doneBytes: 1n, totalBytes: 2n, error: "CRC32C mismatch" } })));
    show("/media/series/5");
    await act(async () => vi.advanceTimersByTimeAsync(0));
    expect(
      screen.getByText("Computing parity group 2 failed: CRC32C mismatch. The next write to the series tries again; a damaged local data shard refuses it."),
    ).toBeVisible();
    await act(async () => vi.advanceTimersByTimeAsync(10000));
    expect(inspectSeries).toHaveBeenCalledOnce();
  });

  it("offers no closing once the series is closed", async () => {
    inspectSeries.mockReturnValue(call(seriesReply({ series: closed, dataShardScratchBytes: undefined })));
    show("/media/series/4");
    expect(await screen.findByRole("heading", { name: "Photos 2025" })).toBeVisible();
    expect(screen.queryByRole("link", { name: "Close the series…" })).not.toBeInTheDocument();
    // A closed series needs no scratch, so its configuration is not a problem of this page.
    expect(screen.queryByText(/scratch directories of Media series/)).not.toBeInTheDocument();
    expect(screen.getByText("Not configured or unreadable")).toBeVisible();
  });

  it("says what to configure while an open series has no scratch directory", async () => {
    inspectSeries.mockReturnValue(call(seriesReply({ parityShardScratchBytes: undefined })));
    show("/media/series/5");
    expect(await screen.findByText(/set paths\.data_shard_scratch and paths\.parity_shard_scratch in config\.yaml and restart the service/)).toBeVisible();
  });

  it("deletes a series without members after confirmation and returns to the list", async () => {
    inspectSeries.mockReturnValue(call(seriesReply({ members: [] })));
    show("/media/series/5");
    expect(await screen.findByText(/^No Media yet\./)).toBeVisible();
    expect(screen.queryByRole("link", { name: "Close the series…" })).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Delete" }));
    const dialog = screen.getByRole("dialog", { name: "Delete Photos 2026?" });
    expect(deleteSeries).not.toHaveBeenCalled();
    await userEvent.click(within(dialog).getByRole("button", { name: "Delete" }));
    await waitFor(() => expect(deleteSeries).toHaveBeenCalledExactlyOnceWith({ id: 5n }));
    await waitFor(() => expect(route()).toHaveTextContent(/^\/media\/series$/));
  });

  it("retries a failed read and rejects an invalid address", async () => {
    inspectSeries.mockImplementationOnce(() => ({ response: Promise.reject(new Error("Library offline")) }));
    const page = show("/media/series/5");
    expect(await screen.findByText("Library offline")).toBeVisible();
    await userEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByRole("heading", { name: "Photos 2026" })).toBeVisible();
    page.unmount();
    show("/media/series/none");
    expect(await screen.findByText("Invalid Media series")).toBeVisible();
    expect(inspectSeries).toHaveBeenCalledTimes(2);
  });
});
