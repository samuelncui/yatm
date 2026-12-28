import { i18n, type MessageDescriptor } from "@lingui/core";
import { msg, plural, t } from "@lingui/core/macro";
import { Feedback } from "@/components/feedback";
import { useCallback, useMemo, useState } from "react";
import { scanJobCli } from "@/api";
import { Job, JobStatus, GetScanJobProgressResponse, MediaKind, ScanFinding, ScanPreviewOutcome, ScanChange, ScanEntry, ScanSeriesResult } from "@/entity";
import { CancelJobButton, JobProgressCard, isJobRunning } from "@/components/job-progress";
import { JobResultsDialog, type JobItemView } from "@/components/job-results-dialog";
import { useJobProgress } from "@/components/use-job-progress";
import { JobResultRow, JobResultText } from "@/components/job-file-list-item";
import type { ProgressRow } from "@/components/job-progress";
import { joinFacts } from "@/tools";

export const ScanCard = ({ job }: { job: Job }) => {
  const [visible, setVisible] = useState(false);
  const loadProgress = useCallback(
    async (signal: AbortSignal) => GetScanJobProgressResponse.create(await scanJobCli.getProgress({ id: job.id }, { abort: signal }).response),
    [job.id],
  );
  const { data, error } = useJobProgress(job.id, visible, isJobRunning(job), loadProgress, t`Could not load scan progress`);
  const scan = data ?? GetScanJobProgressResponse.create();
  const rows = useMemo(() => scanExtraRows(scan), [scan]);
  const resultView = useMemo(() => scanResultView(), []);
  const running = isJobRunning(job);
  const mediaName = job.targetName || scan.mediaIdentity;
  const stopped = job.status === JobStatus.FAILED && scan.incomplete;
  // A Media Scan's result is applied when it completes, and when a read that stopped early recorded what it read. A read
  // that stopped before it read a file of a medium without a Library record creates none, so nothing was recorded.
  const applied = scan.mediaId > 0n && (job.status === JobStatus.COMPLETED || stopped);
  // On a Volume, a changed copy that is not likely damage, and a vanished one, keep their records pending a decision. The copies of
  // a Media series member never do.
  const pending = applied && scan.mediaKind === MediaKind.VOLUME && !scan.series ? Number(scan.changedCount - scan.damagedCount + scan.removedCount) : 0;
  const unread = Number(scan.unreadCount);
  return (
    <JobProgressCard
      job={job}
      progress={scan.progress ?? null}
      rows={rows}
      onVisibilityChange={setVisible}
      extras={
        <>
          {error && <Feedback severity="error">{error}</Feedback>}
          {applied && (
            <Feedback severity={stopped ? "warning" : "info"}>
              {stopped ? (
                <>
                  {t`The read stopped before reaching every file. What it read was recorded to the Media ${mediaName}.`}
                  {unread > 0 &&
                    " " +
                      plural(unread, {
                        one: "# recorded copy it did not reach keeps its record.",
                        other: "# recorded copies it did not reach keep their records.",
                      })}
                </>
              ) : (
                <>
                  {t`The result was recorded to the Media ${mediaName}.`}
                  {scan.incomplete &&
                    " " +
                      (unread > 0
                        ? plural(unread, {
                            one: "The read did not reach every file; # recorded copy keeps its record.",
                            other: "The read did not reach every file; # recorded copies keep their records.",
                          })
                        : t`The read did not reach every file.`)}
                </>
              )}
              {pending > 0 &&
                " " +
                  plural(pending, {
                    one: "# copy differs from its record and is pending a decision. Choose Resolve differences… for this Media on the Media page.",
                    other: "# copies differ from their records and are pending a decision. Choose Resolve differences… for this Media on the Media page.",
                  })}
            </Feedback>
          )}
          {scan.series && <ScanSeriesNotice series={scan.series} />}
        </>
      }
      buttons={
        <>
          {running && <CancelJobButton jobID={job.id} />}
          <JobResultsDialog jobId={job.id} title={t`Scan results`} view={resultView} />
        </>
      }
    />
  );
};

/** What a Media series member shows besides its files that needs attention: data the Library does not record, or its Media header and parity shards. */
const ScanSeriesNotice = ({ series }: { series: ScanSeriesResult }) => {
  if (series.unrecorded) {
    return (
      <Feedback severity="warning">{t`This Media carries data of a Media series that the Library does not record. The Scan covers only its files.`}</Feedback>
    );
  }
  const problems = series.unhealthyParityShards.map((shard) => {
    const group = String(shard.group);
    const index = shard.index;
    return joinFacts([t`Parity group ${group}, parity shard ${index}`, i18n._(findingLabels[shard.finding]), shard.detail]);
  });
  if (series.mediaHeader !== ScanFinding.MATCH && series.mediaHeader !== ScanFinding.NOT_CHECKED) {
    problems.unshift(joinFacts([t`Media header`, i18n._(findingLabels[series.mediaHeader]), series.mediaHeaderDetail]));
  }
  if (problems.length === 0) return null;
  return (
    <Feedback severity="warning">
      {problems.map((problem) => (
        <div key={problem}>{problem}</div>
      ))}
    </Feedback>
  );
};

/** The check of a recorded Media series member: its Media header, and how many of its parity shards passed. */
const scanSeriesRows = (series: ScanSeriesResult): ProgressRow[] => {
  const passed = String(series.healthyParityShardCount);
  const count =
    series.healthyParityShardCount +
    series.damagedParityShardCount +
    series.missingParityShardCount +
    series.unreadableParityShardCount +
    series.unreadParityShardCount;
  const total = String(count);
  return [
    { name: t`Media header`, value: i18n._(findingLabels[series.mediaHeader]) },
    ...(count > 0n ? [{ name: t`Parity shards passed`, value: t`${passed} of ${total}` }] : []),
  ];
};

/** The Scan's business counters, which are independent of the stage's own window. */
export const scanExtraRows = (reply: GetScanJobProgressResponse): ProgressRow[] => [
  { name: t`Added`, value: Number(reply.addedCount) },
  { name: t`Changed`, value: Number(reply.changedCount) },
  { name: t`Removed`, value: Number(reply.removedCount) },
  ...(
    [
      ["movedCount", t`Moved`],
      ["matchedCount", t`Checks passed`],
      ["damagedCount", t`Likely damage`],
      ["missingCount", t`Missing`],
      ["unreadableCount", t`Unreadable`],
      ["unverifiableCount", t`Content not compared`],
      ["previewsReadyCount", t`Previews ready`],
      ["previewsSkippedCount", t`Previews skipped`],
      ["previewsFailedCount", t`Previews failed`],
    ] as const
  )
    .filter(([key]) => reply[key] > 0n)
    .map(([key, name]) => ({ name, value: String(reply[key]) })),
  ...(reply.series && !reply.series.unrecorded ? scanSeriesRows(reply.series) : []),
];

const resultRow = (path: string, description: string) => (
  <JobResultRow component="div" disablePadding>
    <JobResultText primary={path} secondary={description} />
  </JobResultRow>
);

const scanResultView = (): JobItemView => ({
  emptyLabel: t`No file results yet.`,
  listing: "scan-entries",
  cursorOf: (entry: ScanEntry) => String(entry.id),
  render: (entry: ScanEntry) => resultRow(entry.path, scanEntryLabel(entry)),
});

const findingLabels: Record<ScanFinding, MessageDescriptor> = {
  [ScanFinding.UNSPECIFIED]: msg`Not checked`,
  [ScanFinding.NOT_CHECKED]: msg`Not checked`,
  [ScanFinding.MATCH]: msg`Check passed`,
  [ScanFinding.MISMATCH]: msg`Likely damage`,
  [ScanFinding.MISSING]: msg`Missing`,
  [ScanFinding.UNREADABLE]: msg`Unreadable`,
  [ScanFinding.UNVERIFIABLE]: msg`Content not compared`,
};
// An entry reads as what changed about it and, when the read checked it, what the check found.
const changeLabels: Record<ScanChange, MessageDescriptor> = {
  [ScanChange.UNSPECIFIED]: msg({ message: "unspecified", context: "Scan change" }),
  [ScanChange.ADDED]: msg({ message: "added", context: "Scan change" }),
  [ScanChange.CHANGED]: msg({ message: "changed", context: "Scan change" }),
  [ScanChange.REMOVED]: msg({ message: "removed", context: "Scan change" }),
  [ScanChange.UNCHANGED]: msg({ message: "unchanged", context: "Scan change" }),
  [ScanChange.MOVED]: msg({ message: "moved", context: "Scan change" }),
};
const scanEntryLabel = (entry: ScanEntry) => {
  const previewError = entry.previewError;
  const notRead = entry.change === ScanChange.UNSPECIFIED && entry.finding === ScanFinding.NOT_CHECKED;
  // A passed check is the normal outcome and goes unsaid, and so does no check, the default of every entry. Only a Media Scan's
  // recorded copy that is unchanged or moved by its signature cache entry alone says it was not checked, so a trusted-by-cache
  // copy differs from a verified one.
  const unchecked =
    entry.positionId > 0n && entry.finding === ScanFinding.NOT_CHECKED && (entry.change === ScanChange.UNCHANGED || entry.change === ScanChange.MOVED);
  const unsaid = entry.finding === ScanFinding.UNSPECIFIED || entry.finding === ScanFinding.NOT_CHECKED || entry.finding === ScanFinding.MATCH;
  return joinFacts([
    notRead ? t`Not read` : "",
    entry.change !== ScanChange.UNSPECIFIED ? i18n._(changeLabels[entry.change]) : "",
    unchecked || !unsaid ? i18n._(findingLabels[entry.finding]) : "",
    entry.preview === ScanPreviewOutcome.FAILED ? t`Preview failed: ${previewError}` : "",
    entry.preview === ScanPreviewOutcome.SKIPPED ? t`Preview skipped` : "",
    entry.detail,
  ]);
};
