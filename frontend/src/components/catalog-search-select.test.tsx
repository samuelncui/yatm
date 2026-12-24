import { useState } from "react";
import { act, fireEvent, screen, waitFor } from "@testing-library/react";
import { render } from "@/state/test-render";
import { createAppStore } from "@/state/store";
import { loadLocations, saveLocation } from "@/state/locations";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { Location, Media, MediaKind, MediaSeries } from "@/entity";

const { mediaList, listSeries, locations } = vi.hoisted(() => ({ mediaList: vi.fn(), listSeries: vi.fn(), locations: vi.fn() }));
vi.mock("@/api", () => ({ mediaCli: { list: mediaList, listSeries }, locationCli: { list: locations } }));
import { LocationSearchSelect, MediaSearchSelect, SeriesSearchSelect } from "./catalog-search-select";

const media = (id: number, name = `Archive ${id}`) => Media.create({ id: BigInt(id), name, identity: `VOLUME-${id}`, kind: MediaKind.VOLUME });
const call = (value: unknown) => ({ response: Promise.resolve(value) });
const pending = () => {
  let resolve!: (value: unknown) => void;
  const response = new Promise((done) => {
    resolve = done;
  });
  return { response, resolve };
};
const MediaPicker = ({ initial = null, followingControl = false }: { initial?: Media | null; followingControl?: boolean }) => {
  const [value, setValue] = useState<Media | null>(initial);
  return (
    <>
      <MediaSearchSelect value={value} onChange={setValue} />
      <output aria-label="Selection">{value ? String(value.id) : "None"}</output>
      {followingControl && <button>Next field</button>}
    </>
  );
};
const LocationPicker = () => {
  const [value, setValue] = useState<Location | null>(null);
  return (
    <>
      <LocationSearchSelect value={value} onChange={setValue} />
      <output aria-label="Selection">{value ? String(value.id) : "None"}</output>
    </>
  );
};
beforeEach(() => {
  vi.resetAllMocks();
  mediaList.mockReturnValue(call({ media: [media(1)], hasMore: false }));
  locations.mockReturnValue(call({ locations: [], hasMore: false }));
});

describe("Media series selection", () => {
  const series = (id: number) => MediaSeries.create({ id: BigInt(id), name: `Series ${id}`, k: 4, m: 2, shardSizeBytes: 1n << 30n });

  it("asks for open series and pages them by ID", async () => {
    listSeries.mockReturnValueOnce(call({ series: Array.from({ length: 30 }, (_, index) => series(70 - index)), hasMore: true }));
    listSeries.mockReturnValue(call({ series: [series(39)], hasMore: false }));
    render(<SeriesSearchSelect optional value={null} onChange={() => {}} />);
    await userEvent.type(screen.getByRole("combobox", { name: "Media series" }), " ser ");
    expect(await screen.findByRole("option", { name: "Series 70 4+2 · shard size 1 GB" })).toBeInTheDocument();
    expect(listSeries.mock.calls.map(([request]) => request)).toEqual([{ query: "ser", limit: 30n, beforeId: undefined, openOnly: true }]);
    await userEvent.click(screen.getByRole("button", { name: "Next" }));
    expect(await screen.findByRole("option", { name: /^Series 39/ })).toBeInTheDocument();
    expect(listSeries).toHaveBeenLastCalledWith({ query: "ser", limit: 30n, beforeId: 41n, openOnly: true }, { abort: expect.any(AbortSignal) });
    expect(screen.getByRole("button", { name: "Next" })).toBeDisabled();
  });

  it("states that no open series matches", async () => {
    listSeries.mockReturnValue(call({ series: [], hasMore: false }));
    render(<SeriesSearchSelect optional value={null} onChange={() => {}} />);
    await userEvent.click(screen.getByRole("combobox", { name: "Media series" }));
    expect(await screen.findByText("No open Media series")).toBeInTheDocument();
  });
});

describe("Catalog selection", () => {
  it("waits until open and debounces queries without filtering the server result locally", async () => {
    mediaList.mockReturnValue(call({ media: [media(12, "Server match")], hasMore: false }));
    render(<MediaPicker followingControl />);
    expect(mediaList).not.toHaveBeenCalled();
    const input = screen.getByRole("combobox", { name: "Media" });
    await userEvent.type(input, "VOLUME-12");
    expect(await screen.findByRole("option", { name: "Server match Volume · VOLUME-12" })).toBeInTheDocument();
    expect(mediaList).toHaveBeenCalledTimes(1);
    expect(mediaList).toHaveBeenCalledWith(
      { param: { oneofKind: "list", list: { query: "VOLUME-12", kinds: [MediaKind.VOLUME, MediaKind.TAPE, MediaKind.DISC], afterId: 0n, limit: 30n } } },
      { abort: expect.any(AbortSignal) },
    );
    expect(screen.getByRole("status", { name: "Selection" })).toHaveTextContent("None");
    await userEvent.keyboard("{ArrowDown}{Enter}");
    expect(screen.getByRole("status", { name: "Selection" })).toHaveTextContent("12");
    await userEvent.type(input, " changed");
    expect(screen.getByRole("status", { name: "Selection" })).toHaveTextContent("None");
  });

  it("replaces bounded pages and navigates with ID cursors, including by keyboard", async () => {
    mediaList.mockReturnValueOnce(call({ media: Array.from({ length: 30 }, (_, index) => media(index + 1)), hasMore: true }));
    mediaList.mockReturnValue(call({ media: [media(80)], hasMore: false }));
    render(<MediaPicker followingControl />);
    const input = screen.getByRole("combobox", { name: "Media" });
    await userEvent.click(input);
    expect(await screen.findAllByRole("option")).toHaveLength(30);
    await userEvent.keyboard("{ArrowDown}");
    await userEvent.tab();
    expect(screen.getByRole("button", { name: "Next" })).toHaveFocus();
    await userEvent.tab({ shift: true });
    expect(input).toHaveFocus();
    expect(screen.getByRole("listbox")).toBeInTheDocument();
    await userEvent.tab();
    await userEvent.keyboard("{Enter}");
    expect(await screen.findByRole("option", { name: /Archive 80/ })).toBeInTheDocument();
    expect(input).toHaveFocus();
    expect(screen.queryByRole("option", { name: /^Archive 1 Volume/ })).not.toBeInTheDocument();
    expect(screen.getAllByRole("option")).toHaveLength(1);
    expect(screen.getByRole("status", { name: "Selection" })).toHaveTextContent("None");
    expect(mediaList).toHaveBeenLastCalledWith(
      expect.objectContaining({ param: expect.objectContaining({ list: expect.objectContaining({ afterId: 30n }) }) }),
      expect.anything(),
    );
    await userEvent.keyboard("{Escape}");
    await userEvent.click(input);
    expect(screen.queryByRole("progressbar", { name: "Searching Media" })).not.toBeInTheDocument();
    expect(screen.getByRole("option", { name: /Archive 80/ })).toBeInTheDocument();
    expect(screen.getByText("Page 2")).toBeInTheDocument();
    expect(mediaList).toHaveBeenCalledTimes(2);
    await userEvent.click(screen.getByRole("button", { name: "Previous" }));
    await waitFor(() =>
      expect(mediaList).toHaveBeenLastCalledWith(
        expect.objectContaining({ param: expect.objectContaining({ list: expect.objectContaining({ afterId: 0n }) }) }),
        expect.anything(),
      ),
    );
  });

  it.each([false, true])("retains a successful Media query across reopening, including empty=%s, until unmount", async (empty) => {
    vi.useFakeTimers();
    try {
      mediaList.mockReturnValue(call({ media: empty ? [] : [media(12, "Server match")], hasMore: false }));
      const view = render(<MediaPicker />);
      const input = screen.getByRole("combobox", { name: "Media" });
      fireEvent.keyDown(input, { key: "ArrowDown" });
      fireEvent.change(input, { target: { value: "archive" } });
      await act(async () => vi.advanceTimersByTimeAsync(250));
      expect(mediaList).toHaveBeenCalledOnce();
      expect(empty ? screen.getByText("No matching Media") : screen.getByRole("option", { name: /Server match/ })).toBeInTheDocument();
      fireEvent.keyDown(input, { key: "Escape" });
      fireEvent.keyDown(input, { key: "ArrowDown" });
      expect(screen.queryByRole("progressbar", { name: "Searching Media" })).not.toBeInTheDocument();
      expect(empty ? screen.getByText("No matching Media") : screen.getByRole("option", { name: /Server match/ })).toBeInTheDocument();
      await act(async () => vi.advanceTimersByTimeAsync(250));
      expect(mediaList).toHaveBeenCalledOnce();

      fireEvent.change(input, { target: { value: "changed" } });
      await act(async () => vi.advanceTimersByTimeAsync(250));
      expect(mediaList).toHaveBeenCalledTimes(2);
      expect(mediaList).toHaveBeenLastCalledWith(
        expect.objectContaining({ param: expect.objectContaining({ list: expect.objectContaining({ query: "changed", afterId: 0n }) }) }),
        expect.anything(),
      );
      view.unmount();
      render(<MediaPicker />);
      const nextInput = screen.getByRole("combobox", { name: "Media" });
      fireEvent.keyDown(nextInput, { key: "ArrowDown" });
      fireEvent.change(nextInput, { target: { value: "changed" } });
      await act(async () => vi.advanceTimersByTimeAsync(250));
      expect(mediaList).toHaveBeenCalledTimes(3);
    } finally {
      vi.useRealTimers();
    }
  });

  it("does not allow stale searches to replace the current query or reopen a closed popup", async () => {
    const old = pending();
    mediaList.mockReturnValueOnce(old);
    mediaList.mockReturnValue(call({ media: [media(2, "New result")], hasMore: false }));
    render(<MediaPicker />);
    const input = screen.getByRole("combobox", { name: "Media" });
    await userEvent.type(input, "old");
    await waitFor(() => expect(mediaList).toHaveBeenCalledTimes(1));
    const oldSignal = mediaList.mock.calls[0][1].abort as AbortSignal;
    await userEvent.clear(input);
    await userEvent.type(input, "new");
    expect(await screen.findByRole("option", { name: /New result/ })).toBeInTheDocument();
    expect(oldSignal.aborted).toBe(true);
    await act(async () => old.resolve({ media: [media(1, "Old result")], hasMore: false }));
    expect(screen.queryByRole("option", { name: /Old result/ })).not.toBeInTheDocument();
    await userEvent.keyboard("{Escape}");
    expect(screen.queryByRole("listbox")).not.toBeInTheDocument();
  });

  it("shows an empty state and allows retry after server errors", async () => {
    mediaList.mockImplementationOnce(() => ({ response: Promise.reject(new Error("Search failed")) }));
    mediaList.mockReturnValue(call({ media: [], hasMore: false }));
    render(<MediaPicker followingControl />);
    const input = screen.getByRole("combobox", { name: "Media" });
    await userEvent.click(input);
    expect(await screen.findByRole("alert")).toHaveTextContent("Search failed");
    await userEvent.keyboard("{Escape}");
    await userEvent.click(input);
    expect(screen.getByRole("alert")).toHaveTextContent("Search failed");
    expect(mediaList).toHaveBeenCalledOnce();
    await userEvent.tab();
    expect(screen.getByRole("button", { name: "Retry" })).toHaveFocus();
    await userEvent.tab({ shift: true });
    expect(input).toHaveFocus();
    await userEvent.tab();
    await userEvent.keyboard("{Enter}");
    expect(await screen.findByText("No matching Media")).toBeInTheDocument();
    expect(mediaList).toHaveBeenCalledTimes(2);
    expect(input).toHaveFocus();
    expect(screen.getByRole("status", { name: "Selection" })).toHaveTextContent("None");
  });

  it("lets Tab leave the popup and Escape return from its controls to the input", async () => {
    mediaList.mockReturnValue(call({ media: [media(1)], hasMore: true }));
    render(<MediaPicker followingControl />);
    const input = screen.getByRole("combobox", { name: "Media" });
    await userEvent.click(input);
    await screen.findByRole("option");
    await userEvent.tab();
    expect(screen.getByRole("button", { name: "Next" })).toHaveFocus();
    await userEvent.tab();
    expect(screen.getByRole("button", { name: "Next field" })).toHaveFocus();
    expect(screen.queryByRole("listbox")).not.toBeInTheDocument();
    await userEvent.tab({ shift: true });
    expect(input).toHaveFocus();
    await userEvent.keyboard("{ArrowDown}");
    await screen.findByRole("option");
    await userEvent.tab();
    expect(screen.getByRole("button", { name: "Next" })).toHaveFocus();
    await userEvent.keyboard("{Escape}");
    expect(input).toHaveFocus();
    expect(screen.queryByRole("listbox")).not.toBeInTheDocument();
  });

  it("shows an unnamed Media identity only once", async () => {
    mediaList.mockReturnValue(call({ media: [media(7, "")], hasMore: false }));
    render(<MediaPicker />);
    await userEvent.click(screen.getByRole("combobox", { name: "Media" }));
    const option = await screen.findByRole("option", { name: "VOLUME-7 Volume" });
    await userEvent.click(option);
    expect(screen.getByRole("combobox", { name: "Media" })).toHaveValue("VOLUME-7 · Volume");
  });

  it("cancels pending requests when closed or unmounted", async () => {
    const first = pending();
    const second = pending();
    mediaList.mockReturnValueOnce(first).mockReturnValueOnce(second);
    const view = render(<MediaPicker />);
    await userEvent.click(screen.getByRole("combobox", { name: "Media" }));
    await waitFor(() => expect(mediaList).toHaveBeenCalledTimes(1));
    await userEvent.keyboard("{Escape}");
    expect(mediaList.mock.calls[0][1].abort.aborted).toBe(true);
    await userEvent.click(screen.getByRole("combobox", { name: "Media" }));
    await waitFor(() => expect(mediaList).toHaveBeenCalledTimes(2));
    view.unmount();
    expect(mediaList.mock.calls[1][1].abort.aborted).toBe(true);
    await act(async () => {
      first.resolve({ media: [media(1)], hasMore: false });
      second.resolve({ media: [media(2)], hasMore: false });
    });
  });
  it("can clear a selected value without losing the pending first-page response", async () => {
    const first = pending();
    mediaList.mockReturnValue(first);
    render(<MediaPicker initial={media(8)} />);
    await userEvent.click(screen.getByRole("combobox", { name: "Media" }));
    await waitFor(() => expect(mediaList).toHaveBeenCalledTimes(1));
    await userEvent.click(screen.getByRole("button", { name: "Clear" }));
    await act(async () => first.resolve({ media: [media(9)], hasMore: false }));
    expect(await screen.findByRole("option", { name: /Archive 9/ })).toBeInTheDocument();
    expect(screen.getByRole("status", { name: "Selection" })).toHaveTextContent("None");
  });

  it("filters the shared Location catalog by name or path without reading it again", async () => {
    locations.mockReturnValue(
      call({
        locations: [
          Location.create({ id: 4n, name: "Photos", rootPath: "/data/photos" }),
          Location.create({ id: 5n, name: "Imported", rootPath: "/data/imported" }),
        ],
        hasMore: false,
      }),
    );
    const store = createAppStore();
    await loadLocations(store);
    render(<LocationPicker />, { store });
    const input = screen.getByRole("combobox", { name: "Location" });
    await userEvent.type(input, "/data");
    const imported = await screen.findByRole("option", { name: /Imported/ });
    // A registered Location is immediately usable; no confirmation state gates it.
    expect(imported).not.toHaveAttribute("aria-disabled", "true");
    expect(imported).toHaveTextContent("/data/imported");
    expect(locations).toHaveBeenCalledExactlyOnceWith({ query: "", afterId: 0n, limit: 50 });
    await userEvent.clear(input);
    await userEvent.type(input, "PHOTOS");
    expect(screen.getAllByRole("option")).toHaveLength(1);
    expect(screen.queryByRole("option", { name: /Imported/ })).not.toBeInTheDocument();
    await userEvent.keyboard("{Escape}");
    await userEvent.click(input);
    expect(screen.getByRole("option", { name: /Photos/ })).toBeInTheDocument();
    expect(locations).toHaveBeenCalledOnce();
    await userEvent.click(screen.getByRole("option", { name: /Photos/ }));
    expect(screen.getByRole("status", { name: "Selection" })).toHaveTextContent("4");
  });

  it("keeps a failed Location catalog read until explicit Retry across reopening and queries", async () => {
    locations.mockImplementationOnce(() => ({ response: Promise.reject(new Error("Catalog unavailable")) }));
    const store = createAppStore();
    await loadLocations(store);
    render(<LocationPicker />, { store });
    const input = screen.getByRole("combobox", { name: "Location" });
    await userEvent.click(input);
    expect(await screen.findByRole("alert")).toHaveTextContent("Catalog unavailable");
    await userEvent.keyboard("{Escape}");
    await userEvent.type(input, "photos");
    expect(screen.getByRole("alert")).toHaveTextContent("Catalog unavailable");
    expect(locations).toHaveBeenCalledOnce();
    const read = pending();
    locations.mockReturnValueOnce(read);
    await userEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(screen.getByRole("progressbar", { name: "Searching Location" })).toBeVisible();
    await act(async () => read.resolve({ locations: [Location.create({ id: 4n, name: "Photos", rootPath: "/photos" })], hasMore: false }));
    expect(await screen.findByRole("option", { name: /Photos/ })).toBeVisible();
    expect(locations).toHaveBeenCalledTimes(2);
  });

  it("updates a selected Location label from the cached catalog without another read", async () => {
    const location = Location.create({ id: 4n, name: "Photos", rootPath: "/photos" });
    locations.mockReturnValue(call({ locations: [location], hasMore: false }));
    const store = createAppStore();
    await loadLocations(store);
    render(<LocationPicker />, { store });
    const input = screen.getByRole("combobox", { name: "Location" });
    await userEvent.click(input);
    await userEvent.click(screen.getByRole("option", { name: /Photos/ }));
    expect(input).toHaveValue("Photos · /photos");

    act(() => saveLocation(store, Location.create({ ...location, name: "Pictures", rootPath: "/pictures" })));
    expect(input).toHaveValue("Pictures · /pictures");
    expect(screen.getByRole("status", { name: "Selection" })).toHaveTextContent("4");
    await userEvent.click(input);
    expect(screen.getByRole("option", { name: "Pictures /pictures" })).toHaveAttribute("aria-selected", "true");
    expect(locations).toHaveBeenCalledOnce();
  });
});
