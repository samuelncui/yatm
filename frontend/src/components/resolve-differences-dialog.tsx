import { plural, t } from "@lingui/core/macro";
import { useCallback, useEffect, useId, useRef, useState, type FormEvent } from "react";
import {
  Button,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  FormControl,
  FormControlLabel,
  FormLabel,
  List,
  ListItem,
  ListItemText,
  Radio,
  RadioGroup,
} from "@mui/material";
import { toast } from "react-toastify";
import { mediaCli } from "@/api";
import { PositionHealth, ScanContentChoice, ScanVanishedChoice, type Position } from "@/entity";
import { ActionRow } from "@/components/action-row";
import { Feedback } from "@/components/feedback";
import { copyHealthLabel } from "@/components/file-content";
import { errorMessage } from "@/tools";

export const pendingHealth = [PositionHealth.PENDING_CHANGED, PositionHealth.PENDING_VANISHED];
const pageSize = 100n;

const ChoiceGroup = <T extends number>({
  label,
  value,
  options,
  disabled,
  onChange,
}: {
  label: string;
  value: T;
  options: [T, string][];
  disabled: boolean;
  onChange: (value: T) => void;
}) => {
  const labelID = useId();
  return (
    <FormControl fullWidth>
      <FormLabel id={labelID}>{label}</FormLabel>
      <RadioGroup aria-labelledby={labelID} value={value === 0 ? "" : String(value)} onChange={(event) => onChange(Number(event.target.value) as T)}>
        {options.map(([option, text]) => (
          <FormControlLabel key={option} value={String(option)} control={<Radio />} label={text} disabled={disabled} />
        ))}
      </RadioGroup>
    </FormControl>
  );
};

/**
 * Resolves the pending differences a Volume read left on a Media: lists the pending copies and, for each kind,
 * asks whether the difference is the owner's edit or a problem. A kind left unchosen stays pending.
 */
export const ResolveDifferencesDialog = ({
  mediaID,
  mediaName,
  onClose,
  onResolved,
}: {
  mediaID: bigint;
  mediaName: string;
  onClose: () => void;
  onResolved: () => void;
}) => {
  const [positions, setPositions] = useState<Position[]>([]);
  const [more, setMore] = useState(false);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState("");
  const [changed, setChanged] = useState(ScanContentChoice.UNSPECIFIED);
  const [vanished, setVanished] = useState(ScanVanishedChoice.UNSPECIFIED);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  // Which kinds have pending copies; null until both probes have answered. Their failure is apart from the listing's,
  // which every page load clears.
  const [present, setPresent] = useState<{ changed: boolean; vanished: boolean } | null>(null);
  const [probeError, setProbeError] = useState("");
  const [probeAttempt, setProbeAttempt] = useState(0);
  const request = useRef(0);
  const load = useCallback(
    async (afterPath?: string) => {
      const sequence = ++request.current;
      setLoading(true);
      setLoadError("");
      try {
        const reply = await mediaCli.listPositions({ id: mediaID, directory: "", health: pendingHealth, limit: pageSize, afterPath }).response;
        if (sequence !== request.current) return;
        setPositions((current) => (afterPath === undefined ? reply.positions : [...current, ...reply.positions]));
        setMore(reply.hasMore);
      } catch (failure) {
        if (sequence === request.current) setLoadError(errorMessage(failure, t`Could not load the pending differences`));
      } finally {
        if (sequence === request.current) setLoading(false);
      }
    },
    [mediaID],
  );
  useEffect(() => {
    let current = true;
    const probe = (kind: PositionHealth) =>
      mediaCli.listPositions({ id: mediaID, directory: "", health: [kind], limit: 1n }).response.then((reply) => reply.positions.length > 0);
    Promise.all([probe(PositionHealth.PENDING_CHANGED), probe(PositionHealth.PENDING_VANISHED)])
      .then(([changed, vanished]) => current && setPresent({ changed, vanished }))
      .catch((failure: unknown) => current && setProbeError(errorMessage(failure, t`Could not load the pending differences`)));
    return () => {
      current = false;
    };
  }, [mediaID, probeAttempt]);
  useEffect(() => {
    void load();
    return () => {
      request.current += 1;
    };
  }, [load]);

  // A retry repeats what failed: the probes, without whose answer no choice can be offered, and the listing page.
  const retry = () => {
    if (probeError) {
      setProbeError("");
      setProbeAttempt((attempt) => attempt + 1);
    }
    if (loadError) void load(positions.at(-1)?.path);
  };
  // A kind without pending copies shows no group and is sent unchosen.
  const showChanged = !!present?.changed;
  const showVanished = !!present?.vanished;
  const chosen = (showChanged && changed !== ScanContentChoice.UNSPECIFIED) || (showVanished && vanished !== ScanVanishedChoice.UNSPECIFIED);
  const submit = async () => {
    if (!chosen || busy) return;
    setBusy(true);
    setError("");
    try {
      const reply = await mediaCli.resolveDifferences({
        id: mediaID,
        changed: showChanged ? changed : ScanContentChoice.UNSPECIFIED,
        vanished: showVanished ? vanished : ScanVanishedChoice.UNSPECIFIED,
      }).response;
      const count = Number(reply.positionCount);
      toast.success(plural(count, { one: "Resolved # pending difference", other: "Resolved # pending differences" }));
      onClose();
      onResolved();
    } catch (failure) {
      setError(errorMessage(failure, t`Could not resolve the differences`));
      setBusy(false);
    }
  };
  return (
    <Dialog
      open
      onClose={() => !busy && onClose()}
      maxWidth="sm"
      fullWidth
      slotProps={{
        paper: {
          component: "form",
          onSubmit: (event: FormEvent) => {
            event.preventDefault();
            void submit();
          },
        },
      }}
    >
      <DialogTitle>{t`Resolve differences of ${mediaName}`}</DialogTitle>
      <DialogContent dividers>
        {error && <Feedback severity="error">{error}</Feedback>}
        {(loadError || probeError) && (
          <Feedback severity="error" action={<Button onClick={retry}>{t`Try again`}</Button>}>
            {loadError || probeError}
          </Feedback>
        )}
        <List dense disablePadding aria-label={t`Pending differences`} sx={{ maxHeight: 240, overflow: "auto" }}>
          {positions.map((position) => (
            <ListItem key={String(position.id)} disableGutters>
              <ListItemText primary={position.path} secondary={copyHealthLabel(position.health)} />
            </ListItem>
          ))}
        </List>
        {more && (
          <ActionRow>
            <Button disabled={loading} onClick={() => void load(positions.at(-1)?.path)}>
              {t`Load more`}
            </Button>
          </ActionRow>
        )}
        {loading && positions.length === 0 && <p role="status">{t`Loading pending differences…`}</p>}
        {present && !showChanged && !showVanished && <p role="status">{t`No pending differences`}</p>}
        {showChanged && (
          <ChoiceGroup
            label={t`Changed content`}
            value={changed}
            options={[
              [ScanContentChoice.TAKE_CURRENT, t`These are my own edits: take the current content`],
              [ScanContentChoice.MARK_DAMAGED, t`These are problems: mark them damaged and keep their records`],
            ]}
            disabled={busy}
            onChange={setChanged}
          />
        )}
        {showVanished && (
          <ChoiceGroup
            label={t`Gone from the Media`}
            value={vanished}
            options={[
              [ScanVanishedChoice.REMOVE, t`These are my own edits: remove their records`],
              [ScanVanishedChoice.MARK_MISSING, t`These are problems: mark them missing and keep their records`],
            ]}
            disabled={busy}
            onChange={setVanished}
          />
        )}
      </DialogContent>
      <DialogActions>
        <Button type="submit" variant="contained" disabled={busy || !chosen}>
          {busy ? t`Working…` : t`Resolve`}
        </Button>
        <Button disabled={busy} onClick={onClose}>
          {t`Cancel`}
        </Button>
      </DialogActions>
    </Dialog>
  );
};
