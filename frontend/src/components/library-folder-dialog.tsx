import { Dialog, DialogContent, DialogTitle } from "@mui/material";
import { t } from "@lingui/core/macro";
import { DirectoryPicker } from "@/components/directory-picker";

/** Chooses a Library folder for a selection; `onChoose` receives that folder's File ID and name. The folders in `exclude`, and those in `excludeWithin` with all below them, cannot be chosen. */
export const LibraryFolderDialog = ({
  title,
  initialID,
  exclude,
  excludeWithin,
  onChoose,
  onClose,
}: {
  title: string;
  initialID: string;
  exclude?: string[];
  excludeWithin: string[];
  onChoose: (id: string, name: string) => void;
  onClose: () => void;
}) => (
  <Dialog open onClose={onClose} fullWidth maxWidth="sm" slotProps={{ paper: { "aria-label": title } }}>
    <DialogTitle>{title}</DialogTitle>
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
