// @vitest-environment node
import { expect, it, vi } from "vitest";
import { MediaSeries } from "@/entity";
import { photosSeries, seriesMember, seriesReply } from "@/test/media-series";

vi.mock("@/api", () => ({ mediaCli: {} }));
import { memberStates, parityOnMedia, scratchConfigured, scratchPeaks, shardSize } from "./media-series";

const mib = 1n << 20n;

// The sizes the create form shows follow docs/architecture/media-series.md.
it("rounds the shard size down to a whole MiB and never below one, like the server", () => {
  expect(shardSize(1_500_000_000_000n, 4, 2)).toBe((1_500_000_000_000n / 6n / mib) * mib);
  expect(shardSize(6n * mib + 5n, 4, 2)).toBe(mib);
  expect(shardSize(1n, 4, 2)).toBe(mib);
});

it.each([
  // The LTO-5 rows of the scratch table, in shards of capacity / (k + m).
  { k: 4, m: 2, data: 10, parity: 3, closing: 9, shared: 13 },
  { k: 6, m: 2, data: 21, parity: 3, closing: 13, shared: 24 },
  { k: 6, m: 3, data: 21, parity: 6, closing: 21, shared: 27 },
  { k: 8, m: 3, data: 36, parity: 6, closing: 27, shared: 42 },
])("counts the most shards each scratch directory of a $k+$m series holds", ({ k, m, data, parity, closing, shared }) => {
  // One shared directory stays within the ordinary peak whenever k >= 2m - 2.
  expect(scratchPeaks(k, m)).toEqual({ writing: { data, parity, shared }, closing: { data, parity: closing, shared } });
});

it("needs more shared scratch to close a series whose parity outweighs its data", () => {
  // k = 2, m = 4: the last computation holds one data shard beside mk + m(m-1)/2 parity shards.
  expect(scratchPeaks(2, 4)).toMatchObject({ writing: { shared: 13 }, closing: { parity: 14, shared: 15 } });
  expect(scratchPeaks(1, 5)).toMatchObject({ writing: { shared: 16 }, closing: { parity: 15, shared: 16 } });
});

it("names a member's states and its parity on Media", () => {
  expect(memberStates(seriesMember(1).media!)).toEqual(["Sealed"]);
  expect(memberStates(seriesMember(1, { writeState: 1 }).media!)).toEqual(["Not sealed"]);
  expect(memberStates(seriesMember(1, { closing: true, lost: true }).media!)).toEqual(["Sealed", "Closing Media", "Lost"]);
  expect(parityOnMedia(seriesMember(1, {}, 0), photosSeries.m)).toBe("0/2");
  expect(parityOnMedia(seriesMember(1, { closing: true }), photosSeries.m)).toBe("—");
});

it("reads a missing scratch size as a directory that a write cannot use", () => {
  expect(scratchConfigured(seriesReply())).toBe(true);
  expect(scratchConfigured(seriesReply({ dataShardScratchBytes: undefined }))).toBe(false);
  expect(scratchConfigured(seriesReply({ series: MediaSeries.create(photosSeries), parityShardScratchBytes: undefined }))).toBe(false);
});
