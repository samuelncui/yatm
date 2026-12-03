import { t } from "@lingui/core/macro";
import { Fragment, useContext, useEffect, useState, type FormEvent } from "react";
import {
  Button,
  Dialog,
  DialogActions,
  DialogContent,
  DialogContentText,
  DialogTitle,
  FormControl,
  FormControlLabel,
  FormLabel,
  Radio,
  RadioGroup,
} from "@mui/material";
import { mediaCli, scanJobCli } from "@/api";
import { GetScanJobProgressResponse, MediaKind, ScanContentChoice, ScanUnreadChoice, ScanVanishedChoice } from "@/entity";
import { Feedback } from "@/components/feedback";
import { RefreshContext } from "./job-list-state";
import { errorMessage, runUIAction } from "@/tools";

type Choices = { changed: ScanContentChoice; likelyDamaged: ScanContentChoice; vanished: ScanVanishedChoice; unread: ScanUnreadChoice };
const unchosen: Choices = {
  changed: ScanContentChoice.UNSPECIFIED,
  likelyDamaged: ScanContentChoice.UNSPECIFIED,
  vanished: ScanVanishedChoice.UNSPECIFIED,
  unread: ScanUnreadChoice.UNSPECIFIED,
};

/** The kinds of change a result holds that applying may offer a choice for, as the server counts them. */
export const resultKinds = (scan: GetScanJobProgressResponse) => ({
  changed: scan.changedCount - scan.damagedCount,
  likelyDamaged: scan.damagedCount,
  vanished: scan.removedCount,
  unread: scan.unreadCount,
});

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
}) => (
  <FormControl required margin="normal" fullWidth>
    <FormLabel>{label}</FormLabel>
    <RadioGroup value={value === 0 ? "" : String(value)} onChange={(event) => onChange(Number(event.target.value) as T)}>
      {options.map(([option, text]) => (
        <FormControlLabel key={option} value={String(option)} control={<Radio />} label={text} disabled={disabled} />
      ))}
    </RadioGroup>
  </FormControl>
);

/**
 * Applies a READY Media Scan's result. Media that can change in place ask, for each kind of change the result
 * holds, whether it is the owner's edit or a problem, with nothing chosen in advance; other Media and a medium
 * without a record have no such choice. Entries an incomplete read did not reach ask on every kind of recorded
 * Media, whether it changes in place or not.
 */
export const ScanApplyDialog = ({ jobID, scan }: { jobID: bigint; scan: GetScanJobProgressResponse }) => {
  const refresh = useContext(RefreshContext);
  const [open, setOpen] = useState(false);
  const [mutable, setMutable] = useState<boolean | null>(null);
  const [choices, setChoices] = useState(unchosen);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const recorded = scan.mediaId > 0n;
  useEffect(() => {
    if (!open || !recorded) return;
    // The record's capabilities, which the server derives from its profile, say whether it changes in place.
    const controller = new AbortController();
    mediaCli
      .list({ param: { oneofKind: "ids", ids: { ids: [scan.mediaId] } } }, { abort: controller.signal })
      .response.then((reply) => {
        const media = reply.media.find((value) => value.id === scan.mediaId);
        if (!media) throw new Error(t`The scanned Media is missing from the Library.`);
        setMutable(media.capabilities?.mutable ?? false);
      })
      .catch((failure) => {
        if (!controller.signal.aborted) setError(errorMessage(failure, t`Could not load the scanned Media`));
      });
    return () => controller.abort();
  }, [open, recorded, scan.mediaId]);

  const kinds = resultKinds(scan);
  const offered = recorded && mutable === true;
  const needed = {
    changed: offered && kinds.changed > 0n,
    likelyDamaged: offered && kinds.likelyDamaged > 0n,
    vanished: offered && kinds.vanished > 0n,
    unread: recorded && kinds.unread > 0n,
  };
  const chosen =
    (!needed.changed || choices.changed !== ScanContentChoice.UNSPECIFIED) &&
    (!needed.likelyDamaged || choices.likelyDamaged !== ScanContentChoice.UNSPECIFIED) &&
    (!needed.vanished || choices.vanished !== ScanVanishedChoice.UNSPECIFIED) &&
    (!needed.unread || choices.unread !== ScanUnreadChoice.UNSPECIFIED);
  const ready = !busy && (!recorded || mutable !== null) && chosen;
  const close = () => {
    if (busy) return;
    setOpen(false);
    setChoices(unchosen);
    setError("");
  };
  const submit = async () => {
    if (!ready) return;
    setBusy(true);
    setError("");
    try {
      await scanJobCli.apply({
        id: jobID,
        changed: needed.changed ? choices.changed : ScanContentChoice.UNSPECIFIED,
        likelyDamaged: needed.likelyDamaged ? choices.likelyDamaged : ScanContentChoice.UNSPECIFIED,
        vanished: needed.vanished ? choices.vanished : ScanVanishedChoice.UNSPECIFIED,
        unread: needed.unread ? choices.unread : ScanUnreadChoice.UNSPECIFIED,
      }).response;
      setOpen(false);
      setChoices(unchosen);
      runUIAction(refresh, t`The result is being applied, but the Job list could not refresh`);
    } catch (failure) {
      setError(errorMessage(failure, t`Could not apply the result`));
    } finally {
      setBusy(false);
    }
  };
  const identity = scan.mediaIdentity;
  const added = String(scan.addedCount);
  const [changedCount, likelyCount, vanishedCount, unreadCount] = [kinds.changed, kinds.likelyDamaged, kinds.vanished, kinds.unread].map(String);
  const content: [ScanContentChoice, string][] = [
    [ScanContentChoice.TAKE_CURRENT, t`These are my own edits: take the current content`],
    [ScanContentChoice.MARK_DAMAGED, t`These are problems: mark them damaged and keep their records`],
  ];
  return (
    <Fragment>
      <Button size="small" disabled={open} onClick={() => setOpen(true)}>
        {t`Apply result`}
      </Button>
      {open && (
        <Dialog
          open
          onClose={close}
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
          <DialogTitle>{t`Apply the Scan result`}</DialogTitle>
          <DialogContent>
            {error && <Feedback severity="error">{error}</Feedback>}
            {!recorded ? (
              <DialogContentText>
                {scan.mediaKind === MediaKind.TAPE || scan.mediaKind === MediaKind.DISC || scan.mediaKind === MediaKind.VOLUME
                  ? t`${identity} has no Library record. Applying creates it and adds its ${added} readable files as healthy copies.`
                  : t`Applying adds the files this Scan found.`}
              </DialogContentText>
            ) : mutable === false ? (
              <DialogContentText>
                {t`This Media cannot change in place: changed copies, likely damage included, are marked damaged and vanished copies missing, both keeping their records. New files are added, moved copies take their new path, and unchanged copies record their current permissions and modification time, marked healthy when the Scan read them.`}
              </DialogContentText>
            ) : (
              mutable === true && (
                <DialogContentText>
                  {t`New files are added, moved copies take their new path, and unchanged copies record their current permissions and modification time, marked healthy when the Scan read them. Choose how to apply each kind of change below.`}
                </DialogContentText>
              )
            )}
            {needed.changed && (
              <ChoiceGroup
                label={t`Changed content (${changedCount})`}
                value={choices.changed}
                options={content}
                disabled={busy}
                onChange={(changed) => setChoices({ ...choices, changed })}
              />
            )}
            {needed.likelyDamaged && (
              <ChoiceGroup
                label={t`Likely damage: content changed while size and modification time did not (${likelyCount})`}
                value={choices.likelyDamaged}
                options={content}
                disabled={busy}
                onChange={(likelyDamaged) => setChoices({ ...choices, likelyDamaged })}
              />
            )}
            {needed.vanished && (
              <ChoiceGroup
                label={t`Gone from the Media (${vanishedCount})`}
                value={choices.vanished}
                options={[
                  [ScanVanishedChoice.REMOVE, t`These are my own edits: remove their records`],
                  [ScanVanishedChoice.MARK_MISSING, t`These are problems: mark them missing and keep their records`],
                ]}
                disabled={busy}
                onChange={(vanished) => setChoices({ ...choices, vanished })}
              />
            )}
            {needed.unread && (
              <ChoiceGroup
                label={t`Not read: the read did not reach them (${unreadCount})`}
                value={choices.unread}
                options={[
                  [ScanUnreadChoice.KEEP, t`Keep their records as they are`],
                  [ScanUnreadChoice.MARK_UNREADABLE, t`Mark them unreadable`],
                ]}
                disabled={busy}
                onChange={(unread) => setChoices({ ...choices, unread })}
              />
            )}
          </DialogContent>
          <DialogActions>
            <Button type="submit" disabled={!ready}>
              {busy ? t`Applying…` : t`Apply`}
            </Button>
            <Button disabled={busy} onClick={close}>
              {t`Cancel`}
            </Button>
          </DialogActions>
        </Dialog>
      )}
    </Fragment>
  );
};
