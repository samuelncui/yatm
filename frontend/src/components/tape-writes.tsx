import { plural, t } from "@lingui/core/macro";
import { Fragment, useCallback, useEffect, useRef, useState } from "react";
import Button from "@mui/material/Button";
import StorageRoundedIcon from "@mui/icons-material/StorageRounded";
import { Link } from "react-router";

import { mediaCli } from "@/api";
import { ActionRow } from "@/components/action-row";
import { contentTime } from "@/components/content-status";
import { DetailEntry } from "@/components/detail-entry";
import { Feedback } from "@/components/feedback";
import { ListTapeWritesRequest, TapeWriteQuality, type TapeWriteReport } from "@/entity";
import { errorMessage, formatFilesize, joinFacts } from "@/tools";

const percent = (value: number) => `${value.toFixed(1)}%`;

const qualityLabel = (quality: TapeWriteQuality) => {
  switch (quality) {
    case TapeWriteQuality.GOOD:
      return t({ message: "Good", context: "Write quality" });
    case TapeWriteQuality.ABOVE_LIMIT:
      return t({ message: "Above limit", context: "Write quality" });
    default:
      return t({ message: "Unknown", context: "Write quality" });
  }
};

/** The value that decides the quality: the data not written, the share written again or, when the drive does not report that, the extra Tape. */
const decidingValue = (report: TapeWriteReport): string => {
  const notWritten = Number(report.write?.failedDataSets ?? 0n);
  if (notWritten > 0) return plural(notWritten, { one: "# data set not written", other: "# data sets not written" });
  if (report.rewrittenPercent !== undefined) {
    const amount = percent(report.rewrittenPercent);
    return t`${amount} rewritten`;
  }
  if (report.extraCapacityPercent !== undefined) {
    const amount = percent(report.extraCapacityPercent);
    return t`${amount} more Tape`;
  }
  return "";
};

/** One write; a page that starts after a new write arrived holds the last one again. */
const writeKey = (report: TapeWriteReport) => `${report.write?.writtenAtNs}-${report.write?.jobId}`;

/** The writes to one Tape, newest first, as its detail lists them. */
export const TapeWrites = ({ mediaID }: { mediaID: bigint }) => {
  const [reports, setReports] = useState<TapeWriteReport[]>([]);
  const [more, setMore] = useState(false);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const pending = useRef<AbortController>(undefined);

  const load = useCallback(
    async (shown: TapeWriteReport[]) => {
      pending.current?.abort();
      const controller = new AbortController();
      pending.current = controller;
      setLoading(true);
      setError("");
      try {
        const request = ListTapeWritesRequest.create({ id: mediaID, limit: 20n, offset: BigInt(shown.length) });
        const reply = await mediaCli.listTapeWrites(request, { abort: controller.signal }).response;
        if (controller.signal.aborted) return;
        const known = new Set(shown.map(writeKey));
        setReports([...shown, ...reply.reports.filter((report) => !known.has(writeKey(report)))]);
        setMore(reply.hasMore);
      } catch (reason) {
        if (!controller.signal.aborted) setError(errorMessage(reason, t`Could not load the Tape writes`));
      } finally {
        if (!controller.signal.aborted) setLoading(false);
      }
    },
    [mediaID],
  );
  useEffect(() => {
    void load([]);
    return () => pending.current?.abort();
  }, [load]);

  return (
    <section className="file-detail-copies" aria-label={t`Tape writes`}>
      <h3>{t`Tape writes`}</h3>
      {error && (
        <Feedback severity="error" action={<Button onClick={() => void load(reports)}>{t`Try again`}</Button>}>
          {error}
        </Feedback>
      )}
      {loading && reports.length === 0 && (
        <p className="product-muted" role="status">
          {t`Loading Tape writes…`}
        </p>
      )}
      {!loading && !error && reports.length === 0 && <p className="product-muted">{t`No write records yet.`}</p>}
      {reports.map((report) => (
        <TapeWriteEntry key={writeKey(report)} report={report} />
      ))}
      {more && (
        <ActionRow>
          <Button size="small" disabled={loading} onClick={() => void load(reports)}>
            {t`Load more writes`}
          </Button>
        </ActionRow>
      )}
    </section>
  );
};

/** One write with what the drive reported; an alert, a cleaning request and data not written appear only when there are any. */
const TapeWriteEntry = ({ report }: { report: TapeWriteReport }) => {
  const write = report.write;
  const jobNumber = String(write?.jobId ?? 0n);
  const notWritten = Number(write?.failedDataSets ?? 0n);
  const facts: [string, string | undefined][] = [
    [t`Data`, write?.dataBytes === undefined ? undefined : formatFilesize(write.dataBytes)],
    [t`Tape used`, write?.usedBytes === undefined ? undefined : formatFilesize(write.usedBytes)],
    [t`Rewritten`, report.rewrittenPercent === undefined ? undefined : percent(report.rewrittenPercent)],
    [t`Data sets not written`, notWritten > 0 ? String(notWritten) : undefined],
    [t`Drive`, write?.driveSerial || undefined],
    [t`Cleaning`, write?.cleaningRequired ? t`Requested by the drive` : undefined],
    [t`Drive alerts`, joinFacts(report.alerts) || undefined],
  ];
  return (
    <DetailEntry
      id={`tape-write-${writeKey(report)}`}
      icon={<StorageRoundedIcon fontSize="small" />}
      title={contentTime(write?.writtenAtNs || undefined)}
      note={joinFacts([qualityLabel(report.quality), decidingValue(report)])}
    >
      <dl className="file-detail-summary">
        {facts
          .filter(([, value]) => value !== undefined)
          .map(([label, value]) => (
            <Fragment key={label}>
              <dt>{label}</dt>
              <dd>{value}</dd>
            </Fragment>
          ))}
      </dl>
      <Link to={`/jobs/${jobNumber}`}>{t`Job ${jobNumber}`}</Link>
    </DetailEntry>
  );
};
