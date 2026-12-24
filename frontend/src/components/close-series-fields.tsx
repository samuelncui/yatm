import { t } from "@lingui/core/macro";
import { useState } from "react";
import { Alert, Button, LinearProgress } from "@mui/material";

import { SeriesSearchSelect } from "@/components/catalog-search-select";
import { Feedback } from "@/components/feedback";
import { ScratchNotConfigured, scratchConfigured, scratchPeaks, useSeries } from "@/components/media-series";
import type { InspectSeriesResponse, MediaSeries } from "@/entity";
import { formatFilesize } from "@/tools";

/** The open Media series an Archive closes instead of archiving files, starting from the one `initialID` names. */
export function useCloseSeries(initialID?: bigint) {
  // Undefined keeps the series the form was opened for.
  const [choice, setChoice] = useState<MediaSeries | null>();
  const seriesID = choice === undefined ? initialID : choice?.id;
  const details = useSeries(seriesID);
  const { reply } = details;
  const problem = reply ? closingProblem(reply) : "";
  return {
    ...details,
    selected: choice === undefined ? (reply?.series ?? null) : choice,
    setChoice,
    problem,
    // Submitted once its facts show that there is something to close.
    seriesID: reply && !problem ? seriesID : undefined,
  };
}

export type CloseSeries = ReturnType<typeof useCloseSeries>;

const closingProblem = ({ series, members }: InspectSeriesResponse): string => {
  if (series?.closedAtNs !== undefined) return t`This series is already closed.`;
  return members.length ? "" : t`This series has no members, so there is no parity to write.`;
};

/** Chooses the Media series to close and states what closing it takes. */
export const CloseSeriesFields = ({ close, disabled }: { close: CloseSeries; disabled: boolean }) => {
  const { reply } = close;
  const series = reply?.series;
  return (
    <>
      <SeriesSearchSelect value={close.selected} onChange={close.setChoice} disabled={disabled} />
      {close.loading && !reply && <LinearProgress aria-label={t`Reading the Media series`} />}
      {close.error && (
        <Feedback severity="error" action={<Button onClick={close.refresh}>{t`Retry`}</Button>}>
          {close.error}
        </Feedback>
      )}
      {close.problem && <Feedback severity="error">{close.problem}</Feedback>}
      {reply && !scratchConfigured(reply) && <ScratchNotConfigured />}
      {series && !close.problem && <ClosingSummary series={series} />}
    </>
  );
};

const ClosingSummary = ({ series }: { series: MediaSeries }) => {
  const closingMedia = String(series.m);
  const space = formatFilesize(series.shardSizeBytes * BigInt(scratchPeaks(series.k, series.m).closing.parity));
  return (
    <Alert severity="info">
      {t`Writes the remaining parity shards to at most ${closingMedia} closing Media, each a new one. After the first, the series accepts no more members. The parity-shard scratch directory needs up to ${space}.`}
    </Alert>
  );
};
