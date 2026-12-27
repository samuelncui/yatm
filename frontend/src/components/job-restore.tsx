import { plural, t } from "@lingui/core/macro";
import { Fragment, useCallback, useContext, useEffect, useMemo, useRef, useState } from "react";

import Button from "@mui/material/Button";
import Chip from "@mui/material/Chip";
import Stack from "@mui/material/Stack";

import { mediaCli, restoreJobCli } from "@/api";
import {
  CopyStatus,
  GetRestoreJobProgressResponse,
  Job,
  JobResultOrder,
  JobStatus,
  Media,
  RestoreMedia,
  RestoreMediaRequest,
  RestoreSource,
  type RestoreItem,
} from "@/entity";
import { ReadMediaDialog } from "@/components/read-media-dialog";
import { CancelJobButton, JobProgressCard, isJobRunning } from "@/components/job-progress";
import { FileRow, copyStatusLabel } from "@/components/job-file-list-item";
import { JobResultsDialog, type JobItemView } from "@/components/job-results-dialog";
import { useJobProgress } from "@/components/use-job-progress";
import { errorMessage, runUIAction } from "@/tools";
import { RefreshContext } from "./job-list-state";

const mediaPageSize = 100;

// The folder the Job writes to, as it was when the Job was created; a request that is not kept leaves it unknown.
const readRestoreDestination = async (jobID: bigint, signal: AbortSignal): Promise<string> => {
  try {
    const { request } = await restoreJobCli.getCreation({ id: jobID, latest: false }, { abort: signal }).response;
    const destination = request?.spec?.destination;
    return destination?.rootPath ? [destination.rootPath, destination.path].filter(Boolean).join("/") : "";
  } catch {
    return "";
  }
};

// The Media a Job reads, with the Library's record of each.
const readRestoreMedia = async (jobID: bigint, signal: AbortSignal) => {
  const media: RestoreMedia[] = [];
  const storage = new Map<bigint, Media>();
  let cursor = "";
  let hasMore = true;
  while (hasMore) {
    signal.throwIfAborted();
    const response = await restoreJobCli.listMedia(
      {
        id: jobID,
        limit: mediaPageSize,
        cursor,
        order: JobResultOrder.ASCENDING,
        includeTotal: false,
        filterStatus: [],
      },
      { abort: signal },
    ).response;
    media.push(...response.media);
    if (response.media.length > 0) {
      signal.throwIfAborted();
      const catalog = await mediaCli.list({ param: { oneofKind: "ids", ids: { ids: response.media.map((value) => value.mediaId) } } }, { abort: signal })
        .response;
      for (const value of catalog.media) storage.set(value.id, value);
    }
    hasMore = response.hasMore;
    cursor = String(response.media.at(-1)?.mediaId ?? "");
  }
  return { media, storage };
};

export const RestoreCard = ({ job }: { job: Job }) => {
  const [visible, setVisible] = useState(false);
  const listed = useRef<Awaited<ReturnType<typeof readRestoreMedia>> & { signal: AbortSignal; key: string }>(undefined);
  const [destination, setDestination] = useState("");
  useEffect(() => {
    if (!visible) return;
    const controller = new AbortController();
    void readRestoreDestination(job.id, controller.signal).then((value) => {
      if (!controller.signal.aborted) setDestination(value);
    });
    return () => controller.abort();
  }, [visible, job.id]);
  const loadProgress = useCallback(
    async (signal: AbortSignal) => {
      const reply = await restoreJobCli.getProgress({ id: job.id }, { abort: signal }).response;
      const progress = reply.progress ?? null;
      const summary = reply.summary;
      if (job.status === JobStatus.PREPARING) return { progress, summary, media: [], storage: new Map<bigint, Media>() };

      // The Media list counts every copy of the Job. Reading content leaves it as it is, so one list serves
      // until the number of pending files or the phase changes. The signal is new whenever polling starts
      // over, as after the Job started or stopped running, and that reads the list again.
      const key = `${progress?.stage?.phase}:${summary?.pendingFiles}`;
      if (listed.current?.signal !== signal || listed.current.key !== key) {
        listed.current = { signal, key, ...(await readRestoreMedia(job.id, signal)) };
      }
      const { media, storage } = listed.current;
      return { progress, summary, media, storage };
    },
    [job.id, job.status],
  );
  const { data, error } = useJobProgress(job.id, visible, isJobRunning(job), loadProgress, t`Could not load restore progress`);
  const progress = data?.progress ?? null;
  const summary = data?.summary;
  const media = data?.media ?? [];
  const storage = data?.storage;

  // The Media identity labels reuse the storage read; paging stays with the shared list.
  const resultView = useMemo(() => restoreResultView(storage), [storage]);
  const running = isJobRunning(job);
  const pendingMedia = media.filter((value) => value.status === CopyStatus.PENDING).map((value) => value.mediaId);
  const ready = job.status === JobStatus.READY && !running && data !== undefined;
  return (
    <JobProgressCard
      job={job}
      progress={progress}
      onVisibilityChange={setVisible}
      extras={
        <Fragment>
          {destination && <span style={{ overflowWrap: "anywhere" }}>{t`Restore to ${destination}`}</span>}
          {summary && restoreSummary(summary)}
          {error && <Feedback severity="warning">{error}</Feedback>}
          {media.length > 0 && restoreMediaChips(media, storage)}
        </Fragment>
      }
      buttons={
        <Fragment>
          {ready && pendingMedia.length === 0 && !!summary?.pendingFiles && <RestoreWithoutMediaButton jobID={job.id} />}
          {ready && (pendingMedia.length > 0 || !summary?.pendingFiles) && (
            <ReadMediaDialog
              key={job.id.toString()}
              mediaIDs={pendingMedia}
              onRead={async (target) => {
                await restoreJobCli.restoreMedia(RestoreMediaRequest.create({ id: job.id, target })).response;
              }}
            />
          )}
          {running && <CancelJobButton jobID={job.id} />}
          <JobResultsDialog jobId={job.id} title={t`Restore results`} view={resultView} />
        </Fragment>
      }
    />
  );
};

// Files whose bytes are all in the scratch directories restore by themselves; this tries again those that failed.
const RestoreWithoutMediaButton = ({ jobID }: { jobID: bigint }) => {
  const refresh = useContext(RefreshContext);
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState("");
  const submit = async () => {
    setSubmitting(true);
    setError("");
    try {
      await restoreJobCli.restoreMedia(RestoreMediaRequest.create({ id: jobID, withoutMedia: true })).response;
      runUIAction(refresh, t`Restore started, but the Job list could not refresh`);
    } catch (reason) {
      setError(errorMessage(reason, t`Could not start restore`));
    } finally {
      setSubmitting(false);
    }
  };
  return (
    <Fragment>
      <Button size="small" disabled={submitting} onClick={() => void submit()}>
        {t`Restore without Media`}
      </Button>
      {error && <Feedback severity="error">{error}</Feedback>}
    </Fragment>
  );
};

const restoreSummary = (summary: GetRestoreJobProgressResponse["summary"]) => {
  const verified = String(summary!.verifiedFiles);
  const damaged = String(summary!.damagedFiles);
  const unlinked = String(summary!.unlinkedFiles);
  const pending = String(summary!.pendingFiles);
  const failed = String(summary!.failedFiles);
  return (
    <Stack direction="row" spacing={1} sx={{ alignItems: "center", flexWrap: "wrap" }} aria-label={t`Restore results`}>
      <Chip label={t`${verified} verified`} color="success" />
      {summary!.damagedFiles > 0n && <Chip label={t`${damaged} recovered with damage`} color="warning" />}
      {summary!.unlinkedFiles > 0n && <Chip label={t`${unlinked} not linked`} />}
      {summary!.failedFiles > 0n && <Chip label={t`${failed} not restored`} color="error" />}
      {summary!.pendingFiles > 0n && <Chip label={t`${pending} pending`} />}
    </Stack>
  );
};

const mediaStatusLabel = (name: string, status: CopyStatus, rebuildFileCount: bigint) => {
  if (status === CopyStatus.COMPLETED) return name;
  const state = copyStatusLabel(status);
  // A Media can hold copies and what other Media's files are rebuilt from.
  const count = Number(rebuildFileCount);
  if (count > 0) return t`${name}: ${state}, ${plural(count, { one: "rebuilds # file", other: "rebuilds # files" })}`;
  return t`${name}: ${state}`;
};

const restoreMediaChips = (media: RestoreMedia[], storage?: Map<bigint, Media>) => (
  <Stack direction="row" spacing={1} sx={{ flexWrap: "wrap" }}>
    {media.map((value) => (
      <Chip
        key={value.mediaId.toString()}
        label={mediaStatusLabel(storage?.get(value.mediaId)?.name || value.identity, value.status, value.rebuildFileCount)}
        color={value.status === CopyStatus.COMPLETED ? "success" : "primary"}
      />
    ))}
  </Stack>
);

const restoreResultLabel = (item: RestoreItem) => {
  if (item.failed) return t`Not restored`;
  if (item.damaged) return t`Recovered with damage`;
  if (item.status !== CopyStatus.COMPLETED) return undefined;
  return item.linked ? t`Verified · Linked` : t`Verified · Not linked`;
};

// A copy on Media is the ordinary source and is not named.
const restoreSourceLabel = (item: RestoreItem) => {
  if (item.failed) return "";
  if (item.source === RestoreSource.SCRATCH) return t`From the scratch directory`;
  if (item.source === RestoreSource.SERIES) return t`Rebuilt from its Media series`;
  return "";
};

const restoreResultRow = (identity: string | undefined, item: RestoreItem) => (
  <FileRow
    src={{
      path: item.file?.targetPath || item.candidate?.mediaPath || t`Unknown file`,
      size: item.sizeBytes,
      status: item.status,
      resultLabel: restoreResultLabel(item),
      resultMessage: [restoreSourceLabel(item), identity, item.resultMessage].filter(Boolean).join(" · "),
      resultFileID: item.resultFileId,
    }}
  />
);

const restoreResultView = (storage: Map<bigint, Media> | undefined): JobItemView => ({
  emptyLabel: t`No restore results yet.`,
  listing: "restore-files",
  // One composite key spans every Media in a single sequence.
  cursorOf: (item: RestoreItem) => `${item.candidate?.mediaId ?? 0n}:${item.id}`,
  render: (item: RestoreItem) => restoreResultRow(item.candidate ? storage?.get(item.candidate.mediaId)?.identity : undefined, item),
});
import { Feedback } from "@/components/feedback";
