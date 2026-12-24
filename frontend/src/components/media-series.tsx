import { t } from "@lingui/core/macro";
import { useCallback, useEffect, useState } from "react";

import { mediaCli } from "@/api";
import { Feedback } from "@/components/feedback";
import { SeriesWriteState, type InspectSeriesResponse, type Media, type SeriesMember } from "@/entity";
import { errorMessage } from "@/tools";

/** One Media series with its members; `refresh` reads it again and keeps the last reply meanwhile. */
export function useSeries(id: bigint | undefined) {
  const [state, setState] = useState<{ id: bigint; reply?: InspectSeriesResponse; loading: boolean; error: string }>();
  const [attempt, setAttempt] = useState(0);
  useEffect(() => {
    if (!id) {
      // Choosing the same series again later reads it again instead of showing old facts.
      setState(undefined);
      return;
    }
    const controller = new AbortController();
    setState((current) => ({ id, reply: current?.id === id ? current.reply : undefined, loading: true, error: "" }));
    void (async () => {
      try {
        const reply = await mediaCli.inspectSeries({ id }, { abort: controller.signal }).response;
        if (!controller.signal.aborted) setState({ id, reply, loading: false, error: "" });
      } catch (reason) {
        if (controller.signal.aborted) return;
        const error = errorMessage(reason, t`Could not read the Media series`);
        setState((current) => ({ id, reply: current?.reply, loading: false, error }));
      }
    })();
    return () => controller.abort();
  }, [id, attempt]);
  const refresh = useCallback(() => setAttempt((value) => value + 1), []);
  // The render that first sees another ID must not show the previous series.
  const current = id && state?.id === id ? state : undefined;
  return { reply: current?.reply, loading: !!id && (current?.loading ?? true), error: current?.error ?? "", refresh };
}

/** A member's write state and flags, in the words every surface uses. */
export const memberStates = (media: Media): string[] => [
  media.writeState === SeriesWriteState.SEALED ? t`Sealed` : t`Not sealed`,
  ...(media.closing ? [t`Closing Media`] : []),
  ...(media.lost ? [t`Lost`] : []),
];

/** A member's parity on Media out of m; a member that protects no data of its own, such as a closing Media, has none. */
export const parityOnMedia = (member: SeriesMember | undefined, m: number | undefined): string =>
  member?.parityOnMedia === undefined || m === undefined ? "—" : `${member.parityOnMedia}/${m}`;

/** The parity shards a member holds whose latest check found them damaged, missing or unreadable. */
export const unhealthyParityShards = (member: SeriesMember | undefined): string => (member ? String(member.unhealthyParityShardCount) : "—");

/** Why a Job that closes a series cannot write the Media it found registered. */
export const closingMediaRegistered = () => t`This Media is registered in the Library. A closing Media must be new.`;

/** Both scratch directories are usable; InspectSeries leaves out the bytes of one that is not configured or cannot be read. */
export const scratchConfigured = (reply: InspectSeriesResponse) => reply.dataShardScratchBytes !== undefined && reply.parityShardScratchBytes !== undefined;

export const ScratchNotConfigured = () => (
  <Feedback severity="error">
    {t`The scratch directories of Media series are not configured or cannot be read. Writing a series needs both: set paths.data_shard_scratch and paths.parity_shard_scratch in config.yaml and restart the service.`}
  </Feedback>
);

const mib = 1n << 20n;

/** The shard size the server gives a series: the capacity over k + m, in whole MiB and at least one. */
export const shardSize = (capacityBytes: bigint, k: number, m: number): bigint => {
  const size = capacityBytes / BigInt(k + m);
  return size < mib ? mib : size - (size % mib);
};

/**
 * The most shards each scratch directory holds, as docs/architecture/media-series.md derives them, while
 * members are written and while the series closes. Closing with one shared directory peaks at its first
 * computation, which the ordinary peak covers, or at its last one.
 */
export const scratchPeaks = (k: number, m: number) => {
  const data = (k * (k + 1)) / 2;
  const writing = (m * (m + 1)) / 2;
  const closing = m * k + (m * (m - 1)) / 2;
  return {
    writing: { data, parity: writing, shared: data + writing },
    closing: { data, parity: closing, shared: Math.max(data + writing, closing + 1) },
  };
};
