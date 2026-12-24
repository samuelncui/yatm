import { t } from "@lingui/core/macro";
import { useEffect, useId, useRef, useState, type FormEvent } from "react";
import {
  Button,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  Grid,
  Stack,
  Table,
  TableBody,
  TableCell,
  TableContainer,
  TableHead,
  TableRow,
  TextField,
  Typography,
} from "@mui/material";

import { mediaCli } from "@/api";
import { Feedback } from "@/components/feedback";
import { scratchPeaks, shardSize } from "@/components/media-series";
import type { MediaSeries } from "@/entity";
import { errorMessage, formatFilesize } from "@/tools";

const gib = 2 ** 30;
/** A capacity in bytes from its GiB text, or undefined while that is not a positive size. */
const capacityFrom = (text: string): bigint | undefined => {
  const bytes = Math.floor(Number(text) * gib);
  return Number.isSafeInteger(bytes) && bytes > 0 ? BigInt(bytes) : undefined;
};
const wholeNumber = (text: string): number | undefined => (/^[1-9]\d{0,2}$/.test(text) && Number(text) <= 255 ? Number(text) : undefined);

/** Creates a Media series. `capacityBytes` is what the caller knows of the first member's capacity. */
export const CreateSeriesDialog = ({
  capacityBytes,
  onClose,
  onCreated,
}: {
  capacityBytes?: bigint;
  onClose: () => void;
  onCreated: (series: MediaSeries) => void;
}) => {
  const titleID = useId();
  const [name, setName] = useState("");
  const [dataShards, setDataShards] = useState("4");
  const [parityShards, setParityShards] = useState("2");
  // Rounded down, so the suggestion never exceeds the Media.
  const [capacity, setCapacity] = useState(() => (capacityBytes ? String(Math.floor((Number(capacityBytes) / gib) * 100) / 100) : ""));
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const submitting = useRef(false);
  const active = useRef(true);
  useEffect(() => {
    active.current = true;
    return () => {
      active.current = false;
    };
  }, []);

  const k = wholeNumber(dataShards);
  const m = wholeNumber(parityShards);
  const validTotal = k === undefined || m === undefined || k + m <= 256;
  const bytes = capacityFrom(capacity);
  const layout = k !== undefined && m !== undefined && validTotal ? { k, m, bytes } : undefined;
  const ready = !busy && !!name.trim() && !!layout && bytes !== undefined;
  const shardError = t`Enter a whole number from 1 to 255.`;
  const totalError = t`k + m must not exceed 256.`;

  const close = () => {
    if (!submitting.current) onClose();
  };
  const submit = async () => {
    if (submitting.current || !ready || !layout) return;
    submitting.current = true;
    setBusy(true);
    setError("");
    try {
      const { series } = await mediaCli.createSeries({ name: name.trim(), k: layout.k, m: layout.m, capacityBytes: bytes }).response;
      if (!series) throw new Error(t`The new Media series was not returned. Search for it before creating it again.`);
      if (active.current) onCreated(series);
    } catch (reason) {
      if (active.current) setError(errorMessage(reason, t`Could not create the Media series`));
    } finally {
      submitting.current = false;
      if (active.current) setBusy(false);
    }
  };

  return (
    <Dialog
      open
      onClose={close}
      aria-labelledby={titleID}
      maxWidth="sm"
      fullWidth
      slotProps={{
        paper: {
          component: "form",
          onSubmit: (event: FormEvent) => {
            // The dialog renders inside the write form; creating a series does not start that write.
            event.preventDefault();
            event.stopPropagation();
            void submit();
          },
        },
      }}
    >
      <DialogTitle id={titleID}>{t`Create Media series`}</DialogTitle>
      <DialogContent>
        <Grid container spacing={2} sx={{ pt: 1 }}>
          <Grid size={12}>
            <TextField autoFocus required fullWidth label={t`Name`} value={name} disabled={busy} onChange={(event) => setName(event.target.value)} />
          </Grid>
          <Grid size={{ xs: 12, sm: 6 }}>
            <TextField
              required
              fullWidth
              type="number"
              label={t`Data shards per parity group (k)`}
              value={dataShards}
              disabled={busy}
              error={k === undefined || !validTotal}
              helperText={k === undefined ? shardError : validTotal ? undefined : totalError}
              slotProps={{ htmlInput: { min: 1, max: 255, step: 1 } }}
              onChange={(event) => setDataShards(event.target.value)}
            />
          </Grid>
          <Grid size={{ xs: 12, sm: 6 }}>
            <TextField
              required
              fullWidth
              type="number"
              label={t`Parity shards per parity group (m)`}
              value={parityShards}
              disabled={busy}
              error={m === undefined || !validTotal}
              helperText={m === undefined ? shardError : validTotal ? undefined : totalError}
              slotProps={{ htmlInput: { min: 1, max: 255, step: 1 } }}
              onChange={(event) => setParityShards(event.target.value)}
            />
          </Grid>
          <Grid size={12}>
            <TextField
              required
              fullWidth
              type="number"
              label={t`Estimated capacity of one Media (GiB)`}
              value={capacity}
              disabled={busy}
              error={!!capacity && bytes === undefined}
              helperText={t`A Media labeled 1 TB holds about 931 GiB. The series keeps the shard size this gives.`}
              slotProps={{ htmlInput: { min: 0, step: "any" } }}
              onChange={(event) => setCapacity(event.target.value)}
            />
          </Grid>
        </Grid>
        {layout && <SeriesSizes {...layout} />}
        {error && <Feedback severity="error">{error}</Feedback>}
      </DialogContent>
      <DialogActions>
        <Button type="submit" variant="contained" disabled={!ready}>
          {busy ? t`Working…` : t`Create`}
        </Button>
        <Button type="button" disabled={busy} onClick={close}>
          {t`Cancel`}
        </Button>
      </DialogActions>
    </Dialog>
  );
};

// Four columns fit a narrow dialog only with less cell padding.
const labelCell = { pl: 0, pr: 1 };
const sizeCell = { px: { xs: 0.5, sm: 2 } };

/** What k, m and the capacity mean: the losses the series survives, its shard size and its scratch space. */
const SeriesSizes = ({ k, m, bytes }: { k: number; m: number; bytes?: bigint }) => {
  const consecutive = String(k + m);
  const losses = String(m);
  const shard = bytes === undefined ? undefined : shardSize(bytes, k, m);
  const size = shard === undefined ? "—" : formatFilesize(shard);
  const peaks = scratchPeaks(k, m);
  const space = (shards: number) => (shard === undefined ? "—" : formatFilesize(shard * BigInt(shards)));
  return (
    <Stack spacing={1} sx={{ mt: 2 }}>
      <Typography variant="body2">{t`Of any ${consecutive} consecutive Media, ${losses} can be lost.`}</Typography>
      <Typography variant="body2">{t`Shard size: ${size}`}</Typography>
      <Typography variant="body2">{t`The most scratch space the series needs:`}</Typography>
      <TableContainer>
        <Table size="small" aria-label={t`Scratch space`}>
          <TableHead>
            <TableRow>
              <TableCell sx={labelCell} />
              <TableCell sx={sizeCell}>{t`Data-shard directory`}</TableCell>
              <TableCell sx={sizeCell}>{t`Parity-shard directory`}</TableCell>
              <TableCell sx={sizeCell}>{t`One shared directory`}</TableCell>
            </TableRow>
          </TableHead>
          <TableBody>
            {[
              { label: t({ message: "Writing", context: "Scratch space" }), peak: peaks.writing },
              { label: t({ message: "Closing", context: "Scratch space" }), peak: peaks.closing },
            ].map(({ label, peak }) => (
              <TableRow key={label}>
                <TableCell component="th" scope="row" sx={labelCell}>
                  {label}
                </TableCell>
                <TableCell sx={sizeCell}>{space(peak.data)}</TableCell>
                <TableCell sx={sizeCell}>{space(peak.parity)}</TableCell>
                <TableCell sx={sizeCell}>{space(peak.shared)}</TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      </TableContainer>
    </Stack>
  );
};
