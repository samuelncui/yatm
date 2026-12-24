import { InspectSeriesResponse, Media, MediaKind, MediaSeries, SeriesMember, SeriesWriteState } from "../entity";

const gib = 1n << 30n;

/** An open 4+2 series whose shards are 100 GiB. */
export const photosSeries = MediaSeries.create({ id: 5n, name: "Photos 2026", k: 4, m: 2, shardSizeBytes: 100n * gib, createdAtNs: 1786000000000000000n });

/** Member `number` of the series: a sealed Tape unless `media` says otherwise. */
export const seriesMember = (number: number, media: Parameters<typeof Media.create>[0] = {}, parityOnMedia?: number, unhealthyParityShardCount = 0) =>
  SeriesMember.create({
    parityOnMedia,
    unhealthyParityShardCount,
    media: {
      id: BigInt(10 + number),
      kind: MediaKind.TAPE,
      identity: `PHT00${number}`,
      name: `Photos tape ${number}`,
      seriesId: photosSeries.id,
      seriesNumber: BigInt(number),
      writeState: SeriesWriteState.SEALED,
      ...media,
    },
  });

/** The series with two sealed members and both scratch directories configured. */
export const seriesReply = (init: Parameters<typeof InspectSeriesResponse.create>[0] = {}) =>
  InspectSeriesResponse.create({
    series: photosSeries,
    members: [seriesMember(1, {}, 2), seriesMember(2, {}, 1)],
    dataShardScratchBytes: 300n * gib,
    parityShardScratchBytes: 0n,
    ...init,
  });
