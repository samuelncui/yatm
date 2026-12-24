import { t } from "@lingui/core/macro";
import { useRef, useState } from "react";
import { Alert, Button, LinearProgress, Stack } from "@mui/material";

import { archiveJobCli } from "@/api";
import { SeriesSearchSelect } from "@/components/catalog-search-select";
import { CreateSeriesDialog } from "@/components/create-series-dialog";
import { Feedback } from "@/components/feedback";
import { ScratchNotConfigured, scratchConfigured, useSeries } from "@/components/media-series";
import { MediaKind, SeriesWriteState, type InspectSeriesResponse, type Job, type Media, type MediaSeries } from "@/entity";
import { mediaKindLabel } from "@/media-kind";
import { errorMessage, formatFilesize } from "@/tools";

/** The Media a write dialog currently describes. */
export type SeriesWrite = {
  kind: MediaKind;
  /** The write creates a new Media, which may join a series. */
  format: boolean;
  /** The registered Media an APPEND continues. */
  existing?: Media;
  /** The capacity of the chosen Media, when the dialog knows it. */
  capacityBytes?: bigint;
};

/**
 * The Media series a Job's next write concerns. A Job that closes a series names it; any other Job
 * preselects the server's default for the next new Media until the user changes the choice. The Job's
 * progress has both facts; it is read when the dialog opens, and a new Media waits for it, because it
 * joins its series for good.
 */
export function useArchiveSeries(job: Job) {
  const [facts, setFacts] = useState<{ closingID?: bigint; nextClosing: number; defaultID?: bigint }>();
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");
  // Undefined keeps the default; null is the user's choice of no series.
  const [choice, setChoice] = useState<MediaSeries | null>();
  const request = useRef(0);
  const load = async () => {
    const sequence = ++request.current;
    setLoading(true);
    setError("");
    try {
      const progress = await archiveJobCli.getProgress({ id: job.id }).response;
      if (sequence !== request.current) return;
      setFacts({ closingID: progress.closeSeriesId, nextClosing: progress.nextClosingMedia, defaultID: progress.defaultSeriesId });
    } catch (reason) {
      if (sequence === request.current) setError(errorMessage(reason, t`Could not read the Media series of this Job`));
    } finally {
      if (sequence === request.current) setLoading(false);
    }
  };
  const reset = () => {
    request.current++;
    setFacts(undefined);
    setLoading(false);
    setError("");
    setChoice(undefined);
  };
  return { facts, loading, error, choice, setChoice, load, reset };
}

export type ArchiveSeries = ReturnType<typeof useArchiveSeries>;

/** Why a series accepts no further member; empty when it does. */
const refusesMembers = ({ series, members }: InspectSeriesResponse): string => {
  if (series?.closedAtNs !== undefined) return t`This series is closed and accepts no more Media.`;
  return members.some(({ media }) => media?.closing) ? t`This series is being closed and accepts no more members.` : "";
};

/** Why an APPEND to a member is refused; empty when it is not. */
const refusesAppend = (media: Media): string => {
  if (media.lost) return t`This Media is marked lost and takes no more data.`;
  if (media.closing) return t`This Media is a closing Media and holds only parity shards.`;
  return media.writeState === SeriesWriteState.SEALED ? t`This Media is sealed and takes no more data.` : "";
};

/** Resolves the series of the write the dialog currently describes and whether it lets that write start. */
export function useSeriesWrite(archive: ArchiveSeries, write: SeriesWrite) {
  const { facts, choice } = archive;
  const closing = facts?.closingID !== undefined;
  const joined = choice === undefined ? facts?.defaultID : choice?.id;
  const continued = write.existing?.seriesId || undefined;
  const seriesID = closing ? facts.closingID : write.format ? joined : continued;
  const details = useSeries(seriesID);
  const { reply } = details;
  const unavailable = !!reply && !scratchConfigured(reply);
  const refusal = write.format && !closing && reply ? refusesMembers(reply) : continued && write.existing ? refusesAppend(write.existing) : "";
  // A new Media waits for the facts of its series; an APPEND already has its own.
  const known = write.format || closing ? !!facts && (!seriesID || !!reply) : true;
  return {
    ...archive,
    write,
    closing,
    continued,
    details,
    unavailable,
    refusal,
    selected: choice === undefined ? (write.format ? (reply?.series ?? null) : null) : choice,
    // A Job that closes a series names it itself.
    targetID: write.format && !closing ? seriesID : undefined,
    canSubmit: known && !unavailable && !refusal,
  };
}

export type ArchiveSeriesWrite = ReturnType<typeof useSeriesWrite>;

/** What the whole dialog states before a storage type is chosen: a failed read, or the closing Media this write is. */
export const ArchiveSeriesNotice = ({ series }: { series: ArchiveSeriesWrite }) => (
  <>
    {series.error && (
      <Feedback
        severity="error"
        action={
          <Button disabled={series.loading} onClick={() => void series.load()}>
            {t`Retry`}
          </Button>
        }
      >
        {series.error}
      </Feedback>
    )}
    {series.closing && (
      <>
        {series.details.reply && <ClosingMediaNotice reply={series.details.reply} next={series.facts?.nextClosing ?? 0} />}
        <SeriesDetailFeedback series={series} />
      </>
    )}
  </>
);

/** Closing Media are written in order: the r-th one takes parity shard r of every group. */
const ClosingMediaNotice = ({ reply, next }: { reply: InspectSeriesResponse; next: number }) => {
  const series = reply.series;
  if (!series) return null;
  const name = series.name;
  if (next === 0) return <Alert severity="info">{t`This Job closes the Media series ${name}.`}</Alert>;
  const number = String(next);
  const total = String(series.m);
  const size = formatFilesize(series.shardSizeBytes * BigInt(series.k - 1 + next));
  return (
    <Alert severity="info">
      {t`This Job closes the Media series ${name}. Next is closing Media ${number} of ${total}, a new Media that holds up to ${size} of parity shards.`}
    </Alert>
  );
};

const SeriesDetailFeedback = ({ series }: { series: ArchiveSeriesWrite }) => {
  // A failed computation stops no write here: the server computes again and refuses what it cannot use.
  const reason = series.details.reply?.computation?.error;
  return (
    <>
      {series.details.error && (
        <Feedback severity="error" action={<Button onClick={series.details.refresh}>{t`Retry`}</Button>}>
          {series.details.error}
        </Feedback>
      )}
      {series.unavailable && <ScratchNotConfigured />}
      {reason && (
        <Feedback severity="warning">
          {t`Computing parity for this series failed: ${reason}. The next write to the series tries again; a damaged local data shard refuses it.`}
        </Feedback>
      )}
      {series.refusal && <Feedback severity="error">{series.refusal}</Feedback>}
    </>
  );
};

/** The series part of one storage choice: a select for a new Media, or the series an APPEND continues. */
export const ArchiveSeriesFields = ({ series, submitting }: { series: ArchiveSeriesWrite; submitting: boolean }) => {
  const [creating, setCreating] = useState(false);
  const { write, details } = series;
  const reply = details.reply;
  if (!write.format) {
    if (!series.continued || !write.existing) return null;
    const number = String(write.existing.seriesNumber);
    const name = reply?.series?.name;
    return (
      <>
        <Alert severity="info">{name ? t`Media series ${name}, series number ${number}.` : t`Media series member, series number ${number}.`}</Alert>
        <SeriesDetailFeedback series={series} />
      </>
    );
  }
  if (series.closing)
    return reply ? (
      <Stack useFlexGap spacing={1} sx={{ my: 1 }}>
        <SeriesMixWarning reply={reply} kind={write.kind} />
      </Stack>
    ) : null;
  const waiting = !series.facts || (details.loading && !reply);
  const next = reply ? String((reply.members.at(-1)?.media?.seriesNumber ?? 0n) + 1n) : "";
  return (
    <Stack useFlexGap spacing={1} sx={{ mt: 2, mb: 1 }}>
      <Stack direction="row" spacing={1} sx={{ alignItems: "flex-start" }}>
        <SeriesSearchSelect
          optional
          value={series.selected}
          disabled={submitting || !series.facts}
          helperText={next ? t`The new Media gets series number ${next}.` : t`Optional. Parity lets the Media of a series replace a lost one.`}
          onChange={series.setChoice}
        />
        <Button type="button" disabled={submitting || !series.facts} sx={{ mt: 1, flexShrink: 0 }} onClick={() => setCreating(true)}>
          {t`Create…`}
        </Button>
      </Stack>
      {waiting && !series.error && <LinearProgress aria-label={t`Reading the Media series`} />}
      <SeriesDetailFeedback series={series} />
      {reply && !series.refusal && <SealNotice reply={reply} />}
      {reply && <SeriesMixWarning reply={reply} kind={write.kind} />}
      {creating && (
        <CreateSeriesDialog
          capacityBytes={write.capacityBytes}
          onClose={() => setCreating(false)}
          onCreated={(created) => {
            setCreating(false);
            series.setChoice(created);
          }}
        />
      )}
    </Stack>
  );
};

/** Starting the next member seals the last one. */
const SealNotice = ({ reply }: { reply: InspectSeriesResponse }) => {
  const last = reply.members.at(-1)?.media;
  if (!last || last.lost || last.writeState !== SeriesWriteState.WRITING) return null;
  const name = last.name || last.identity;
  const number = String(last.seriesNumber);
  return <Alert severity="info">{t`${name} (series number ${number}) is not sealed. This write seals it, and it takes no more writes.`}</Alert>;
};

/** A series takes any Media, but one shard size and one level of encryption suit it best. */
const SeriesMixWarning = ({ reply, kind }: { reply: InspectSeriesResponse; kind: MediaKind }) => {
  const members = reply.members.flatMap(({ media }) => (media && !media.lost ? [media] : []));
  const kinds = [...new Set(members.map((media) => media.kind))];
  const kindNames = kinds.map(mediaKindLabel).join(", ");
  const kindName = mediaKindLabel(kind);
  // Every Tape FORMAT generates a key; a Volume and a Disc hold plaintext.
  const exposes = kind !== MediaKind.TAPE && members.some((media) => media.kind === MediaKind.TAPE && media.encryptionKeySaved);
  return (
    <>
      {kinds.some((value) => value !== kind) && (
        <Alert severity="warning">
          {t`This Media is ${kindName}, and the series has ${kindNames}. All members share one shard size, so their capacities should match.`}
        </Alert>
      )}
      {exposes && <Alert severity="warning">{t`This Media is not encrypted. It exposes data that the encrypted Tapes of this series protect.`}</Alert>}
    </>
  );
};
