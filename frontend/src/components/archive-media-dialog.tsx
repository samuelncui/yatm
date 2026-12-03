import { t } from "@lingui/core/macro";
import { Fragment, useContext, useEffect, useRef, useState, type FormEvent } from "react";

import Button from "@mui/material/Button";
import Dialog from "@mui/material/Dialog";
import DialogActions from "@mui/material/DialogActions";
import DialogContent from "@mui/material/DialogContent";
import DialogTitle from "@mui/material/DialogTitle";
import MenuItem from "@mui/material/MenuItem";
import TextField from "@mui/material/TextField";

import { archiveJobCli } from "@/api";
import type { Job } from "@/entity";
import { ArchiveDiscFields, useArchiveDisc } from "@/components/archive-disc-fields";
import { ArchiveTapeFields } from "@/components/archive-tape-fields";
import { ArchiveVolumeFields, useArchiveVolume } from "@/components/archive-volume-fields";
import { Feedback } from "@/components/feedback";
import { useArchiveTape } from "@/components/use-archive-tape";
import { RefreshContext } from "./job-list-state";
import { errorMessage, runUIAction } from "@/tools";

/** Chooses the Media a READY Archive writes to and starts that write. */
export const WriteMediaDialog = ({ job }: { job: Job }) => {
  const refresh = useContext(RefreshContext);
  const [dialogOpen, setDialogOpen] = useState(false);
  const [opening, setOpening] = useState(false);
  const [backend, setBackend] = useState<"tape" | "volume" | "disc">("volume");
  const [submitting, setSubmitting] = useState(false);
  const [submitError, setSubmitError] = useState("");
  const tape = useArchiveTape({ opening, onError: setSubmitError });
  const disc = useArchiveDisc({ settings: tape.defaults, opening, refreshSettings: tape.refreshDevices });
  const volume = useArchiveVolume({ settings: tape.defaults, opening });
  const request = useRef(0);
  useEffect(() => {
    const current = request;
    return () => {
      current.current++;
    };
  }, []);

  const open = async () => {
    const sequence = ++request.current;
    setDialogOpen(true);
    setOpening(true);
    setSubmitError("");
    await Promise.allSettled([tape.load(), disc.load(), volume.load()]);
    if (sequence === request.current) setOpening(false);
  };
  const resetDialog = () => {
    request.current++;
    tape.reset();
    disc.reset();
    volume.reset();
    setDialogOpen(false);
    setOpening(false);
    setBackend("volume");
    setSubmitting(false);
    setSubmitError("");
  };
  const close = () => {
    if (!submitting) resetDialog();
  };
  const submit = async () => {
    if (!canSubmit) return;
    setSubmitting(true);
    setSubmitError("");
    try {
      const target = backend === "volume" ? volume.target() : backend === "disc" ? disc.target() : tape.target();
      await archiveJobCli.writeMedia({ id: job.id, target }).response;
      resetDialog();
      runUIAction(refresh, t`Archive started, but the Job list could not refresh`);
    } catch (reason) {
      setSubmitError(errorMessage(reason, t`Unable to start the Media write`));
      setSubmitting(false);
    }
  };
  const canSubmit = !submitting && (backend === "volume" ? volume.canSubmit : backend === "disc" ? disc.canSubmit : tape.canSubmit);
  return (
    <Fragment>
      <Button size="small" disabled={dialogOpen || submitting} onClick={open}>
        {t`Choose archive storage`}
      </Button>
      {dialogOpen && (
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
          <DialogTitle>{t`Choose archive storage`}</DialogTitle>
          <DialogContent>
            <TextField
              select
              required
              margin="normal"
              label={t`Storage type`}
              fullWidth
              value={backend}
              disabled={submitting}
              onChange={(event) => {
                const selected = event.target.value as "tape" | "volume" | "disc";
                setBackend(selected);
                if (selected === "tape") tape.selectSoleDevice();
              }}
            >
              <MenuItem value="tape">{t`Tape`}</MenuItem>
              <MenuItem value="volume">{t`Volume`}</MenuItem>
              {!!disc.devices.devices?.length && <MenuItem value="disc">{t`Disc`}</MenuItem>}
            </TextField>
            {backend === "volume" ? (
              <ArchiveVolumeFields volume={volume} submitting={submitting} />
            ) : backend === "disc" ? (
              <ArchiveDiscFields disc={disc} submitting={submitting} />
            ) : (
              <ArchiveTapeFields tape={tape} submitting={submitting} />
            )}
            {submitError && <Feedback severity="error">{submitError}</Feedback>}
          </DialogContent>
          <DialogActions>
            <Button type="submit" disabled={!canSubmit}>
              {t`Start archive`}
            </Button>
            <Button disabled={submitting} onClick={close}>
              {t`Cancel`}
            </Button>
          </DialogActions>
        </Dialog>
      )}
    </Fragment>
  );
};
