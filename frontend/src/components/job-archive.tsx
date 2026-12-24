import { t } from "@lingui/core/macro";
import { Fragment, useCallback, useState, type ReactNode } from "react";
import { Link } from "react-router";

import { archiveJobCli } from "@/api";
import { ArchiveItem, GetArchiveJobProgressResponse, Job, JobStatus, type ArchiveParityShard } from "@/entity";
import { WriteMediaDialog } from "@/components/archive-media-dialog";
import { Feedback } from "@/components/feedback";
import { CancelJobButton, JobProgressCard, isJobRunning } from "@/components/job-progress";
import { FileRow } from "@/components/job-file-list-item";
import { JobResultsDialog, type JobItemView } from "@/components/job-results-dialog";
import { useJobProgress } from "@/components/use-job-progress";

export const ArchiveCard = ({ job }: { job: Job }) => {
  const [visible, setVisible] = useState(false);
  const loadProgress = useCallback(
    async (signal: AbortSignal) => GetArchiveJobProgressResponse.create(await archiveJobCli.getProgress({ id: job.id }, { abort: signal }).response),
    [job.id],
  );
  const { data, error: progressError } = useJobProgress(job.id, visible, isJobRunning(job), loadProgress, t`Could not load archive progress`);
  const archive = data ?? GetArchiveJobProgressResponse.create();
  const progress = archive.progress ?? null;

  const running = isJobRunning(job);
  return (
    <JobProgressCard
      job={job}
      progress={progress}
      items={archive.closeSeriesId === undefined ? "files" : "parity-shards"}
      onVisibilityChange={setVisible}
      extras={
        <>
          {progressError && <Feedback severity="warning">{progressError}</Feedback>}
          {archiveExtras(archive)}
        </>
      }
      buttons={
        <Fragment>
          {job.status === JobStatus.READY && !running && <WriteMediaDialog key={job.id.toString()} job={job} />}
          {running && <CancelJobButton jobID={job.id} />}
          <JobResultsDialog jobId={job.id} title={t`Archive results`} view={archiveResultView()} />
        </Fragment>
      }
    />
  );
};

/** The target Media count skips, the companion Preview the Archive started, or the reason it could not be created. */
export const archiveExtras = (reply: GetArchiveJobProgressResponse): ReactNode => {
  const targetReached = String(reply.skippedTargetReachedCount ?? 0n);
  const alreadyOnMedia = String(reply.skippedAlreadyOnMediaCount ?? 0n);
  const previewError = reply.previewError;
  return (
    <>
      {!!reply.skippedTargetReachedCount && <span>{t`${targetReached} skipped: target Media count reached`}</span>}
      {!!reply.skippedAlreadyOnMediaCount && <span>{t`${alreadyOnMedia} already on this Media`}</span>}
      {!!reply.previewJobId && <Link to={`/jobs/${reply.previewJobId}`}>{t`View preview job`}</Link>}
      {reply.previewError && <Feedback severity="warning">{t`Preview creation failed: ${previewError}`}</Feedback>}
    </>
  );
};

const archiveResultView = (): JobItemView => ({
  emptyLabel: t`No archive results yet.`,
  listing: "archive-files",
  // A parity shard has no path, so the pages after its row continue by offset.
  cursorOf: (item: ArchiveItem) => item.file?.targetPath ?? "",
  render: (item: ArchiveItem) =>
    item.parityShard ? (
      <ParityShardRow item={item} shard={item.parityShard} />
    ) : (
      <FileRow src={{ path: item.file?.mediaPath || item.file?.targetPath || t`Unknown file`, size: item.sizeBytes, status: item.status }} />
    ),
});

/** One parity shard that a Job closing a Media series writes. */
const ParityShardRow = ({ item, shard }: { item: ArchiveItem; shard: ArchiveParityShard }) => {
  const group = String(shard.group);
  const index = String(shard.index);
  const closingMedia = String(shard.closingMedia);
  return (
    <FileRow
      src={{
        path: t`Parity group ${group} · parity shard ${index}`,
        size: item.sizeBytes,
        status: item.status,
        resultMessage: t`closing Media ${closingMedia}`,
      }}
    />
  );
};
