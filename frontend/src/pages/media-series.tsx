import { t } from "@lingui/core/macro";
import { useCallback, useEffect, useRef, useState, type ReactNode } from "react";
import { Link, Route, Routes, useNavigate, useParams } from "react-router";
import { Box, Button, Card, Chip, LinearProgress, Stack, Table, TableBody, TableCell, TableContainer, TableHead, TableRow, Typography } from "@mui/material";
import format from "format-duration";

import { mediaCli } from "@/api";
import { ActionRow } from "@/components/action-row";
import { useActionDialog } from "@/components/action-dialog";
import { contentTime } from "@/components/content-status";
import { CreateSeriesDialog } from "@/components/create-series-dialog";
import { Feedback } from "@/components/feedback";
import { ScratchNotConfigured, memberStates, parityOnMedia, scratchConfigured, unhealthyParityShards, useSeries } from "@/components/media-series";
import { PageHeading } from "@/components/page-heading";
import { SettingsSection } from "@/components/settings-page";
import type { InspectSeriesResponse, MediaSeries, SeriesComputation } from "@/entity";
import { mediaKindLabel } from "@/media-kind";
import { errorMessage, formatFilesize } from "@/tools";

const listPageSize = 100n;
// A long name wraps, but not into single letters while the table can scroll.
const nameCell = { overflowWrap: "anywhere", minWidth: 120 };
const computationPollMs = 2000;

export const MediaSeriesBrowser = () => (
  <Routes>
    <Route index element={<SeriesList />} />
    <Route path=":id" element={<SeriesRoute />} />
  </Routes>
);

const SeriesPage = ({ title, actions, children }: { title: string; actions?: ReactNode; children: ReactNode }) => (
  // The page scrolls outside the stack, so its cards keep their full height.
  <Box sx={{ width: "100%", height: "100%", p: 3, overflowY: "auto", textAlign: "left" }}>
    <Stack useFlexGap spacing={2}>
      <PageHeading title={title} actions={actions} />
      {children}
    </Stack>
  </Box>
);

const seriesState = (series: MediaSeries) =>
  series.closedAtNs === undefined ? t({ message: "Open", context: "Media series state" }) : t({ message: "Closed", context: "Media series state" });

const SeriesList = () => {
  const navigate = useNavigate();
  const [creating, setCreating] = useState(false);
  const [series, setSeries] = useState<MediaSeries[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const request = useRef(0);
  const load = useCallback(async () => {
    const sequence = ++request.current;
    setLoading(true);
    setError("");
    try {
      const rows: MediaSeries[] = [];
      for (;;) {
        const reply = await mediaCli.listSeries({ query: "", limit: listPageSize, beforeId: rows.at(-1)?.id, openOnly: false }).response;
        if (sequence !== request.current) return;
        rows.push(...reply.series);
        if (!reply.hasMore || !reply.series.length) break;
      }
      setSeries(rows);
    } catch (reason) {
      if (sequence === request.current) setError(errorMessage(reason, t`Could not read the Media series`));
    } finally {
      if (sequence === request.current) setLoading(false);
    }
  }, []);
  useEffect(() => {
    const pending = request;
    void load();
    return () => {
      pending.current++;
    };
  }, [load]);
  return (
    <SeriesPage title={t`Media series`}>
      {loading && <LinearProgress aria-label={t`Reading the Media series`} />}
      {error && <Feedback severity="error">{error}</Feedback>}
      {!!series.length && (
        <Card>
          <TableContainer>
            <Table aria-label={t`Media series`} size="small">
              <TableHead>
                <TableRow>
                  <TableCell>{t`Name`}</TableCell>
                  <TableCell>{t`State`}</TableCell>
                  <TableCell>{t`Data and parity shards`}</TableCell>
                  <TableCell>{t`Shard size`}</TableCell>
                  <TableCell>{t`Created`}</TableCell>
                </TableRow>
              </TableHead>
              <TableBody>
                {series.map((value) => (
                  <TableRow key={String(value.id)} hover>
                    <TableCell sx={nameCell}>
                      <Link to={String(value.id)}>{value.name}</Link>
                    </TableCell>
                    <TableCell>{seriesState(value)}</TableCell>
                    <TableCell>{`${value.k}+${value.m}`}</TableCell>
                    <TableCell>{formatFilesize(value.shardSizeBytes)}</TableCell>
                    <TableCell>{contentTime(value.createdAtNs || undefined)}</TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </TableContainer>
        </Card>
      )}
      {!loading && !error && !series.length && (
        <Typography variant="body2" color="text.secondary">
          {t`No Media series yet.`}
        </Typography>
      )}
      <ActionRow>
        <Button variant="contained" onClick={() => setCreating(true)}>
          {t`Create…`}
        </Button>
        <Button disabled={loading} onClick={() => void load()}>
          {t`Refresh`}
        </Button>
      </ActionRow>
      {creating && <CreateSeriesDialog onClose={() => setCreating(false)} onCreated={(created) => navigate(`/media/series/${created.id}`)} />}
    </SeriesPage>
  );
};

const SeriesRoute = () => {
  const { id = "" } = useParams();
  if (!/^[1-9]\d*$/.test(id))
    return (
      <SeriesPage title={t`Media series`}>
        <Feedback severity="error">{t`Invalid Media series`}</Feedback>
      </SeriesPage>
    );
  return <SeriesDetail key={id} id={BigInt(id)} />;
};

const SeriesDetail = ({ id }: { id: bigint }) => {
  const navigate = useNavigate();
  const { ask, dialog } = useActionDialog();
  const { reply, loading, error, refresh } = useSeries(id);
  const series = reply?.series;
  // Only a running parity computation changes without an action of the user.
  const computing = !!reply?.computation && !reply.computation.error;
  useEffect(() => {
    if (!computing || loading) return;
    const timer = setTimeout(refresh, computationPollMs);
    return () => clearTimeout(timer);
  }, [computing, loading, refresh]);
  const failure = error && (
    <Feedback severity="error" action={<Button onClick={refresh}>{t`Retry`}</Button>}>
      {error}
    </Feedback>
  );
  if (!series) return <SeriesPage title={t`Media series`}>{failure || <LinearProgress aria-label={t`Reading the Media series`} />}</SeriesPage>;
  const name = series.name;
  const open = series.closedAtNs === undefined;
  const members = reply.members.length;
  return (
    <SeriesPage title={name} actions={<Chip size="small" label={seriesState(series)} variant="outlined" />}>
      {failure}
      {open && !scratchConfigured(reply) && <ScratchNotConfigured />}
      {reply.computation && <ComputationState computation={reply.computation} />}
      <SettingsSection>
        <SeriesFacts reply={reply} series={series} />
      </SettingsSection>
      <SettingsSection title={t`Members`}>
        {members ? (
          <MemberTable reply={reply} m={series.m} />
        ) : (
          <Typography variant="body2" color="text.secondary">
            {t`No Media yet. An Archive adds a member when it writes a new Media.`}
          </Typography>
        )}
      </SettingsSection>
      <ActionRow>
        {open && members > 0 && (
          <Button component={Link} to={`/archive?close_series=${series.id}`} variant="contained">
            {t`Close the series…`}
          </Button>
        )}
        <Button disabled={loading} onClick={refresh}>
          {t`Refresh`}
        </Button>
        {!members && (
          <Button
            color="error"
            onClick={() =>
              ask({
                title: t`Delete ${name}?`,
                confirmLabel: t`Delete`,
                danger: true,
                children: <p>{t`This Media series has no members. Its record and its scratch files are removed.`}</p>,
                onConfirm: async () => {
                  await mediaCli.deleteSeries({ id: series.id }).response;
                  navigate("/media/series");
                },
              })
            }
          >
            {t`Delete`}
          </Button>
        )}
      </ActionRow>
      {dialog}
    </SeriesPage>
  );
};

const SeriesFacts = ({ reply, series }: { reply: InspectSeriesResponse; series: MediaSeries }) => {
  const scratch = (bytes?: bigint) => (bytes === undefined ? t`Not configured or unreadable` : formatFilesize(bytes));
  const facts = [
    [t`Data shards per parity group (k)`, String(series.k)],
    [t`Parity shards per parity group (m)`, String(series.m)],
    [t`Shard size`, formatFilesize(series.shardSizeBytes)],
    [t`Created`, contentTime(series.createdAtNs || undefined)],
    ...(series.closedAtNs === undefined ? [] : [[t`Closed`, contentTime(series.closedAtNs)]]),
    [t`Data-shard scratch in use`, scratch(reply.dataShardScratchBytes)],
    [t`Parity-shard scratch in use`, scratch(reply.parityShardScratchBytes)],
  ];
  return (
    <Box component="dl" sx={{ m: 0, display: "grid", gridTemplateColumns: { xs: "1fr 1fr", sm: "minmax(200px, 0.35fr) 1fr" }, gap: "10px 16px" }}>
      {facts.map(([label, value]) => (
        <Box key={label} sx={{ display: "contents" }}>
          <Typography component="dt" variant="body2" color="text.secondary">
            {label}
          </Typography>
          <Typography component="dd" variant="body2" sx={{ m: 0 }}>
            {value}
          </Typography>
        </Box>
      ))}
    </Box>
  );
};

const MemberTable = ({ reply, m }: { reply: InspectSeriesResponse; m: number }) => (
  <TableContainer>
    <Table aria-label={t`Members`} size="small">
      <TableHead>
        <TableRow>
          <TableCell>{t`Series number`}</TableCell>
          <TableCell>{t`Media`}</TableCell>
          <TableCell>{t`Type`}</TableCell>
          <TableCell>{t`State`}</TableCell>
          <TableCell>{t`Parity on Media`}</TableCell>
          <TableCell>{t`Damaged, missing or unreadable parity shards`}</TableCell>
        </TableRow>
      </TableHead>
      <TableBody>
        {reply.members.flatMap((member) => {
          const media = member.media;
          if (!media) return [];
          return [
            <TableRow key={String(media.id)}>
              <TableCell>{String(media.seriesNumber)}</TableCell>
              <TableCell sx={nameCell}>
                {media.name || media.identity}
                {media.name && media.name !== media.identity && (
                  <Typography variant="caption" color="text.secondary" component="div">
                    {media.identity}
                  </Typography>
                )}
              </TableCell>
              <TableCell>{mediaKindLabel(media.kind)}</TableCell>
              <TableCell>{memberStates(media).join(" · ")}</TableCell>
              <TableCell>{parityOnMedia(member, m)}</TableCell>
              <TableCell>{unhealthyParityShards(member)}</TableCell>
            </TableRow>,
          ];
        })}
      </TableBody>
    </Table>
  </TableContainer>
);

/** The parity computation that runs now, or why the last one stopped. */
const ComputationState = ({ computation }: { computation: SeriesComputation }) => {
  const group = String(computation.group);
  const reason = computation.error;
  if (reason)
    return (
      <Feedback severity="warning">
        {t`Computing parity group ${group} failed: ${reason}. The next write to the series tries again; a damaged local data shard refuses it.`}
      </Feedback>
    );
  const done = formatFilesize(computation.doneBytes);
  const total = formatFilesize(computation.totalBytes);
  const duration = computation.remainingMs === undefined ? "" : format(Number(computation.remainingMs));
  const remaining = duration ? t`About ${duration}` : t`Estimating…`;
  const percentage = computation.totalBytes > 0n ? Math.min(100, (Number(computation.doneBytes) / Number(computation.totalBytes)) * 100) : 0;
  return (
    <SettingsSection title={t`Computing parity`}>
      <LinearProgress variant="determinate" value={percentage} aria-label={t`Computing parity`} />
      <Typography variant="body2">{t`Parity group ${group} · ${done} of ${total} · Remaining: ${remaining}`}</Typography>
    </SettingsSection>
  );
};
