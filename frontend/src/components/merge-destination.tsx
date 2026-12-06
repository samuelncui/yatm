import { t } from "@lingui/core/macro";
import { Dialog, DialogContent, DialogTitle } from "@mui/material";
import { DirectoryPicker } from "@/components/directory-picker";

/** Chooses the Library folder a selection merges into; `onChoose` receives that folder's File ID and name. The selection's current folder and the selected folders cannot be chosen. */
export const MergeDestinationDialog = ({
  initialID,
  exclude,
  excludeWithin,
  onChoose,
  onClose,
}: {
  initialID: string;
  exclude: string[];
  excludeWithin: string[];
  onChoose: (id: string, name: string) => void;
  onClose: () => void;
}) => (
  <Dialog open onClose={onClose} fullWidth maxWidth="sm" slotProps={{ paper: { "aria-label": t`Merge into…` } }}>
    <DialogTitle>{t`Merge into…`}</DialogTitle>
    <DialogContent dividers sx={{ p: 2 }}>
      <DirectoryPicker
        library
        exclude={exclude}
        excludeWithin={excludeWithin}
        rootName={t`Library`}
        initialPath={initialID}
        onChoose={onChoose}
        onClose={onClose}
      />
    </DialogContent>
  </Dialog>
);
