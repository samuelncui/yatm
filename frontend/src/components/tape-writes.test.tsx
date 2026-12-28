import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { TapeWriteQuality, TapeWriteReport } from "@/entity";
import { TapeWrites } from "./tape-writes";

const { listTapeWrites } = vi.hoisted(() => ({ listTapeWrites: vi.fn() }));
vi.mock("@/api", () => ({ mediaCli: { listTapeWrites } }));

const call = (value: unknown) => ({ response: Promise.resolve(value) });
const { GOOD, ABOVE_LIMIT, UNKNOWN } = TapeWriteQuality;
const write = { writtenAtNs: 1787216640000000000n, jobId: 9n, driveSerial: "DRV1", dataBytes: 100n << 30n, usedBytes: 109n << 30n, failedDataSets: 0n };
const report = (rest: Partial<TapeWriteReport> = {}) =>
  TapeWriteReport.create({ write, rewrittenPercent: 0.42, extraCapacityPercent: 9, quality: GOOD, ...rest });
const older = (rest: Partial<TapeWriteReport> = {}) => report({ write: { ...write, writtenAtNs: 5n, jobId: 8n }, ...rest });
const list = () => render(<TapeWrites mediaID={3n} />, { wrapper: MemoryRouter });
const entries = () => screen.getAllByRole("button", { expanded: false });

beforeEach(() => {
  vi.clearAllMocks();
  listTapeWrites.mockReturnValue(call({ reports: [report()], hasMore: false }));
});

describe("the writes of a Tape", () => {
  it("name the quality, and hold what the drive reported", async () => {
    const user = userEvent.setup();
    list();
    const heading = await screen.findByRole("button", { name: /Good, 0.4% rewritten/ });
    expect(listTapeWrites.mock.calls[0][0].id).toBe(3n);
    await user.click(heading);
    const facts = within(screen.getByRole("region", { name: /Good, 0.4% rewritten/ }));
    for (const [label, value] of [
      ["Data", "100 GB"],
      ["Tape used", "109 GB"],
      ["Rewritten", "0.4%"],
      ["Drive", "DRV1"],
    ])
      expect(facts.getByText(label).nextElementSibling).toHaveTextContent(value);
    expect(facts.queryByText("Drive alerts")).not.toBeInTheDocument();
    expect(facts.getByRole("link", { name: "Job 9" })).toHaveAttribute("href", "/jobs/9");
    expect(facts.queryByRole("alert")).not.toBeInTheDocument();
  });

  it.each([
    ["the share written again", { rewrittenPercent: 8.7, quality: ABOVE_LIMIT }, "Above limit, 8.7% rewritten"],
    ["the extra Tape of a drive that counts no rewrites", { rewrittenPercent: undefined, quality: ABOVE_LIMIT }, "Above limit, 9.0% more Tape"],
    ["data that was not written", { write: { ...write, failedDataSets: 1n }, quality: ABOVE_LIMIT }, "Above limit, 1 data set not written"],
  ])("name %s as a fact, not as an error", async (_, rest, note) => {
    listTapeWrites.mockReturnValue(call({ reports: [report(rest)], hasMore: false }));
    list();
    await userEvent.click(await screen.findByRole("button", { name: new RegExp(`${note}$`) }));
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  });

  it("say when the drive asked for a cleaning", async () => {
    listTapeWrites.mockReturnValue(
      call({ reports: [report({ write: { ...write, cleaningRequired: true }, alerts: ["Media life", "Clean now"] })], hasMore: false }),
    );
    list();
    await userEvent.click(await screen.findByRole("button", { name: /Good/ }));
    expect(screen.getByText("Cleaning").nextElementSibling).toHaveTextContent("Requested by the drive");
    expect(screen.getByText("Drive alerts").nextElementSibling).toHaveTextContent("Media life, Clean now");
  });

  it("leave out what the drive did not report", async () => {
    listTapeWrites.mockReturnValue(
      call({ reports: [TapeWriteReport.create({ write: { writtenAtNs: 5n, jobId: 8n }, quality: UNKNOWN })], hasMore: false }),
    );
    list();
    await userEvent.click(await screen.findByRole("button", { name: /Unknown$/ }));
    expect(screen.queryByText("Data")).not.toBeInTheDocument();
    expect(screen.queryByText("Drive")).not.toBeInTheDocument();
  });

  it("continue a long history and keep what they have when that fails", async () => {
    const user = userEvent.setup();
    listTapeWrites.mockReturnValueOnce(call({ reports: [report()], hasMore: true }));
    list();
    await screen.findByRole("button", { name: /Good/ });
    listTapeWrites.mockImplementationOnce(() => ({ response: Promise.reject(new Error("no connection")) }));
    await user.click(screen.getByRole("button", { name: "Load more writes" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("no connection");
    expect(entries()).toHaveLength(1);

    // A write that ended meanwhile moves the last entry to the next page, where it is not shown again.
    listTapeWrites.mockReturnValueOnce(call({ reports: [report(), older()], hasMore: false }));
    await user.click(screen.getByRole("button", { name: "Try again" }));
    await vi.waitFor(() => expect(entries()).toHaveLength(2));
    expect(listTapeWrites.mock.calls[2][0].offset).toBe(1n);
    expect(screen.queryByRole("button", { name: "Load more writes" })).not.toBeInTheDocument();
  });

  it("say that there are none", async () => {
    listTapeWrites.mockReturnValue(call({ reports: [], hasMore: false }));
    list();
    expect(await screen.findByText("No write records yet.")).toBeInTheDocument();
  });
});
