import { t } from "@lingui/core/macro";
import { ActionRow } from "@/components/action-row";
import { Feedback } from "@/components/feedback";
import { ListPlaceholder } from "@/components/list-placeholder";
import { useEffect, useRef, useState } from "react";
import { Alert, Box, Button, Dialog, DialogActions, DialogContent, DialogTitle, LinearProgress, Stack } from "@mui/material";
import type { FileData } from "@samuelncui/chonky";
import { restoreJobCli } from "@/api";
import { EstimateRestoreJobRequest, type FileVersion } from "@/entity";
import { errorMessage, formatFilesize, joinFacts } from "@/tools";
import { PreviewMedia } from "@/components/file-preview";
import { SavedVersionChoice } from "@/components/saved-version-choice";
import { useContentPreview } from "./use-content-preview";
import { versionArchiveLabel } from "@/components/content-status";
import { useFileVersionPages } from "./use-file-versions";
const versionNumberLabel = (id: bigint, current: boolean) => {
  const number = String(id);
  return current ? t`Version #${number} (current selection)` : t`Version #${number}`;
};

export const ChooseVersionDialog = ({
  file,
  selectedVersion,
  cutoff,
  allowDamagedCopies = false,
  onClose,
  onChoose,
}: {
  file: FileData;
  selectedVersion?: FileVersion;
  cutoff?: bigint;
  allowDamagedCopies?: boolean;
  onClose: () => void;
  onChoose: (version: FileVersion) => Promise<void>;
}) => {
  const fileName = file.name;
  const selectedVersionID = selectedVersion?.id;
  const { versions, more, loading, failure, load } = useFileVersionPages(file.libraryFileID, selectedVersionID);
  const [selectedID, setSelectedID] = useState(selectedVersionID);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const mounted = useRef(true);
  useEffect(() => {
    mounted.current = true;
    setSelectedID(selectedVersionID);
    setError("");
    return () => {
      mounted.current = false;
    };
  }, [file.libraryFileID, selectedVersionID]);
  const loadError = failure === undefined ? "" : errorMessage(failure, t`Load versions failed`);
  const choices = selectedVersion && !versions.some((version) => version.id === selectedVersion.id) ? [selectedVersion, ...versions] : versions;
  const selected = choices.find((version) => version.id === selectedID);
  const choose = async () => {
    if (!selected || saving) return;
    setSaving(true);
    setError("");
    try {
      await onChoose(selected);
      if (mounted.current) onClose();
    } catch (error) {
      if (mounted.current) setError(errorMessage(error, t`Select version failed`));
    } finally {
      if (mounted.current) setSaving(false);
    }
  };
  return (
    <Dialog open onClose={() => !saving && onClose()} maxWidth="sm" fullWidth>
      <DialogTitle>{t`Choose a version of ${fileName}`}</DialogTitle>
      <DialogContent dividers>
        {loading && (choices.length ? <LinearProgress /> : <ListPlaceholder loading label={t`Loading saved versions…`} />)}
        {(error || loadError) && (
          <Feedback
            severity="error"
            action={
              <Button
                disabled={loading}
                onClick={() => {
                  setError("");
                  void load();
                }}
              >
                {t`Retry`}
              </Button>
            }
          >
            {error || loadError}
          </Feedback>
        )}
        {!loading && !error && !loadError && choices.length === 0 && <ListPlaceholder label={t`No saved versions.`} />}
        <Stack spacing={1}>
          {choices.map((version) => (
            <SavedVersionChoice key={String(version.id)} selected={version.id === selectedID} disabled={saving} onClick={() => setSelectedID(version.id)}>
              <span>
                {joinFacts([versionArchiveLabel(version), formatFilesize(version.sizeBytes)])}
                <small>{versionNumberLabel(version.id, version.id === selectedVersionID)}</small>
              </span>
            </SavedVersionChoice>
          ))}
        </Stack>
        {more && (
          <ActionRow>
            <Button disabled={loading || saving} onClick={() => void load(versions.at(-1)?.id)}>
              {t`More versions`}
            </Button>
          </ActionRow>
        )}
        {selected && <VersionDetails key={String(selected.id)} version={selected} cutoff={cutoff} allowDamagedCopies={allowDamagedCopies} />}
      </DialogContent>
      <DialogActions>
        <Button variant="contained" disabled={!selected || saving} onClick={() => void choose()}>
          {t`Choose version`}
        </Button>
        <Button disabled={saving} onClick={onClose}>
          {t`Cancel`}
        </Button>
      </DialogActions>
    </Dialog>
  );
};

const VersionDetails = ({ version, cutoff, allowDamagedCopies }: { version: FileVersion; cutoff?: bigint; allowDamagedCopies: boolean }) => {
  const { assets: preview, error: previewError, reload: reloadPreview } = useContentPreview(version.signature);
  // Without a usable copy, Restore still tries the Media series of a copy on a member.
  const [unavailable, setUnavailable] = useState<"copy" | "series">();
  const [availabilityError, setAvailabilityError] = useState("");
  const [availabilityAttempt, setAvailabilityAttempt] = useState(0);
  useEffect(() => {
    let active = true;
    setUnavailable(undefined);
    setAvailabilityError("");
    void restoreJobCli
      .estimate(EstimateRestoreJobRequest.create({ fileVersionIds: [version.id], allowDamagedCopies }))
      .response.then((availability) => {
        if (!active) return;
        if (!availability.result) throw new Error(t`Selection estimate is missing`);
        if (availability.result.missingCopyCount === 0n) return;
        setUnavailable(availability.result.seriesCopyCount > 0n ? "series" : "copy");
      })
      .catch((error) => {
        if (active) setAvailabilityError(errorMessage(error, t`Could not check this version`));
      });
    return () => {
      active = false;
    };
  }, [version.id, allowDamagedCopies, availabilityAttempt]);
  const afterCutoff = cutoff !== undefined && version.firstArchivedAtNs !== undefined && version.firstArchivedAtNs > cutoff;
  return (
    <Stack spacing={1}>
      {!!preview?.length && (
        <Box sx={{ "& img": { maxWidth: "100%", maxHeight: 180, objectFit: "contain" } }}>
          <PreviewMedia key={JSON.stringify(preview)} assets={preview} />
        </Box>
      )}
      {afterCutoff ? <Alert severity="info">{t`This custom version was saved after the selected time.`}</Alert> : null}
      {unavailable === "copy" && <Alert severity="warning">{t`No usable archived copy.`}</Alert>}
      {unavailable === "series" && <Alert severity="info">{t`No usable archived copy. Restore tries to rebuild it from its Media series.`}</Alert>}
      {previewError && (
        <Feedback severity="info" action={<Button onClick={reloadPreview}>{t`Retry Preview`}</Button>}>
          {previewError}
        </Feedback>
      )}
      {availabilityError && (
        <Feedback severity="warning" action={<Button onClick={() => setAvailabilityAttempt((value) => value + 1)}>{t`Retry availability`}</Button>}>
          {availabilityError}
        </Feedback>
      )}
    </Stack>
  );
};
