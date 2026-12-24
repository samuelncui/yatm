import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { photosSeries } from "@/test/media-series";

const { createSeries } = vi.hoisted(() => ({ createSeries: vi.fn() }));
vi.mock("@/api", () => ({ mediaCli: { createSeries } }));
import { CreateSeriesDialog } from "./create-series-dialog";

const show = (capacityBytes?: bigint) => {
  const onCreated = vi.fn();
  const onClose = vi.fn();
  const outer = vi.fn((event: Event) => event.preventDefault());
  render(
    <form onSubmit={(event) => outer(event.nativeEvent)}>
      <CreateSeriesDialog capacityBytes={capacityBytes} onCreated={onCreated} onClose={onClose} />
    </form>,
  );
  return { onCreated, onClose, outer };
};
const field = (name: RegExp) => screen.getByRole("spinbutton", { name });
const cells = (row: string) =>
  within(within(screen.getByRole("table", { name: "Scratch space" })).getByRole("row", { name: new RegExp(`^${row}`) }))
    .getAllByRole("cell")
    .map((cell) => cell.textContent);

beforeEach(() => {
  createSeries.mockReset().mockReturnValue({ response: Promise.resolve({ series: photosSeries }) });
});

describe("create series form", () => {
  it("starts from 4+2 and shows the shard size and the scratch space of each directory", async () => {
    show(600n << 30n);
    expect(field(/^Data shards/)).toHaveValue(4);
    expect(field(/^Parity shards/)).toHaveValue(2);
    // Prefilled from the capacity the write dialog knows.
    expect(field(/^Estimated capacity/)).toHaveValue(600);
    expect(screen.getByText("Shard size: 100 GB")).toBeVisible();
    expect(screen.getByText("Of any 6 consecutive Media, 2 can be lost.")).toBeVisible();
    expect(cells("Writing")).toEqual(["1000 GB", "300 GB", "1.27 TB"]);
    expect(cells("Closing")).toEqual(["1000 GB", "900 GB", "1.27 TB"]);
  });

  it("creates the series without submitting the write form around it", async () => {
    const { onCreated, outer } = show();
    const create = screen.getByRole("button", { name: "Create" });
    expect(field(/^Estimated capacity/)).toHaveValue(null);
    expect(cells("Writing")).toEqual(["—", "—", "—"]);
    expect(create).toBeDisabled();
    await userEvent.type(screen.getByRole("textbox", { name: "Name" }), " Photos 2026 ");
    expect(create).toBeDisabled();
    await userEvent.type(field(/^Estimated capacity/), "1.5");
    await userEvent.click(create);
    expect(createSeries).toHaveBeenCalledExactlyOnceWith({ name: "Photos 2026", k: 4, m: 2, capacityBytes: 1610612736n });
    await waitFor(() => expect(onCreated).toHaveBeenCalledWith(photosSeries));
    expect(outer).not.toHaveBeenCalled();
  });

  it.each([
    { k: "0", m: "2", message: "Enter a whole number from 1 to 255." },
    { k: "4", m: "256", message: "Enter a whole number from 1 to 255." },
    { k: "200", m: "57", message: "k + m must not exceed 256." },
  ])("refuses k $k with m $m", async ({ k, m, message }) => {
    show(600n << 30n);
    await userEvent.type(screen.getByRole("textbox", { name: "Name" }), "Photos");
    await userEvent.clear(field(/^Data shards/));
    await userEvent.type(field(/^Data shards/), k);
    await userEvent.clear(field(/^Parity shards/));
    await userEvent.type(field(/^Parity shards/), m);
    expect(screen.getAllByText(message).length).toBeGreaterThan(0);
    expect(screen.getByRole("button", { name: "Create" })).toBeDisabled();
    expect(screen.queryByRole("table", { name: "Scratch space" })).not.toBeInTheDocument();
  });

  it("accepts the largest layout and keeps a refused series for correction", async () => {
    createSeries.mockImplementation(() => ({ response: Promise.reject(new Error("the name is longer than 256 bytes")) }));
    const { onCreated } = show(600n << 30n);
    await userEvent.type(screen.getByRole("textbox", { name: "Name" }), "Photos");
    await userEvent.clear(field(/^Data shards/));
    await userEvent.type(field(/^Data shards/), "254");
    await userEvent.click(screen.getByRole("button", { name: "Create" }));
    expect(await screen.findByText("the name is longer than 256 bytes")).toBeVisible();
    expect(screen.getByRole("textbox", { name: "Name" })).toHaveValue("Photos");
    expect(onCreated).not.toHaveBeenCalled();
  });
});
