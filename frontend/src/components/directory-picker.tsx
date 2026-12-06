import { t } from "@lingui/core/macro";
import { Feedback } from "@/components/feedback";
import { useCallback, useEffect, useRef, useState } from "react";
import {
  Alert,
  Breadcrumbs,
  breadcrumbsClasses,
  Button,
  buttonClasses,
  CircularProgress,
  IconButton,
  List,
  ListItemButton,
  ListItemIcon,
  ListItemText,
  Tooltip,
} from "@mui/material";
import { ArrowUpward, ErrorOutlineOutlined, FolderOutlined } from "@mui/icons-material";
import { filesCli } from "@/api";
import { EntryKind, FileOperationKind, FileScope, FilesInclude, type FilesEntry } from "@/entity";
import { filesEntryLibraryID, libraryDirectoryReference, locationDirectoryReference } from "@/components/files-browser";
import { errorMessage } from "@/tools";
import { ActionRow } from "./action-row";

/**
 * The picker browses one Location, whose directories are named by path, or the Library, whose
 * folders are named by File ID with the root as "0". `onChoose` receives that path or ID and the
 * chosen folder's name. A Library picker cannot choose the IDs in `exclude`, nor `excludeWithin`
 * or anything below them; navigation still works.
 */
type DirectoryPickerProps = (
  | { locationID: bigint; library?: undefined; exclude?: undefined; excludeWithin?: undefined }
  | { library: true; locationID?: undefined; exclude?: string[]; excludeWithin?: string[] }
) & {
  initialPath?: string;
  rootName?: string;
  onNewDirectory?: (path: string) => void;
  onChoose: (path: string, name: string) => void;
  onClose: () => void;
};

export const DirectoryPicker = (props: DirectoryPickerProps) => (
  <DirectoryPickerContents key={`${props.library ? "library" : props.locationID}:${props.initialPath ?? ""}`} {...props} />
);

const libraryRootID = "0";

// listLocationDirectories reads one live directory completely, so the picker shows the
// whole list at once instead of following a cursor.
export const listLocationDirectories = async (locationID: bigint | undefined, path: string, signal: AbortSignal) => {
  signal.throwIfAborted();
  const call = filesCli.list(
    {
      directory: locationID === undefined ? libraryDirectoryReference(path || libraryRootID) : locationDirectoryReference(String(locationID), path),
      scope: FileScope.ALL,
      batchSize: 500,
      include: [FilesInclude.NAVIGATION, FilesInclude.OPERATIONS],
    },
    { abort: signal },
  );
  const entries: FilesEntry[] = [];
  let breadcrumbs: FilesEntry[] = [];
  let directory: FilesEntry | undefined;
  for await (const batch of call.responses) {
    signal.throwIfAborted();
    entries.push(...batch.entries);
    if (batch.breadcrumbs.length) breadcrumbs = batch.breadcrumbs;
    directory = batch.directory ?? directory;
  }
  signal.throwIfAborted();
  return { entries, breadcrumbs, directory };
};

/** The server answers for the directory it was asked about; only its kind and operations decide. */
export function canChooseLocationDirectory(entry: FilesEntry | undefined) {
  return !entry?.error && entry?.kind === EntryKind.DIRECTORY && entry.operations.includes(FileOperationKind.MKDIR);
}

type DirectoryRow = { name: string; path: string; error?: string };
// A row's key is its Location path, or its Library File ID.
const rowKey = (entry: FilesEntry, library: boolean) => (library ? String(filesEntryLibraryID(entry) ?? "") : entry.path);
const DirectoryPickerContents = ({
  locationID,
  library: libraryScope,
  exclude,
  excludeWithin,
  initialPath = "",
  rootName = "/",
  onNewDirectory,
  onChoose,
  onClose,
}: DirectoryPickerProps) => {
  const library = !!libraryScope;
  const rootKey = library ? libraryRootID : "";
  const [path, setPath] = useState(initialPath || rootKey);
  const [rows, setRows] = useState<DirectoryRow[]>([]);
  const [breadcrumbs, setBreadcrumbs] = useState<DirectoryRow[]>([]);
  const [writable, setWritable] = useState(false);
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(true);
  const request = useRef<AbortController | null>(null);
  // One live directory read returns every entry, so the picker selects the directories itself and
  // shows the whole list instead of following a cursor.
  const load = useCallback(async () => {
    request.current?.abort();
    const controller = new AbortController();
    request.current = controller;
    setLoading(true);
    try {
      const page = await listLocationDirectories(library ? undefined : locationID, path, controller.signal);
      if (controller.signal.aborted) return;
      const toRow = (entry: FilesEntry): DirectoryRow => ({ name: entry.name, path: rowKey(entry, library), error: entry.error || undefined });
      setRows(page.entries.filter((entry) => entry.kind === EntryKind.DIRECTORY || entry.error).map(toRow));
      setBreadcrumbs(page.breadcrumbs.map(toRow).filter((entry) => entry.path !== rootKey));
      setWritable(canChooseLocationDirectory(page.directory));
      setError("");
    } catch (error) {
      if (!controller.signal.aborted) {
        setRows([]);
        setError(errorMessage(error, t`Could not browse directory`));
      }
    } finally {
      if (!controller.signal.aborted) setLoading(false);
    }
  }, [path, locationID, library, rootKey]);
  useEffect(() => {
    const pending = request;
    void load();
    return () => pending.current?.abort();
  }, [load]);
  const navigate = (nextPath: string) => {
    if (nextPath === path) return;
    request.current?.abort();
    setPath(nextPath);
    setRows([]);
    setBreadcrumbs([]);
    setWritable(false);
    setError("");
    setLoading(true);
  };
  const descend = (row: DirectoryRow) => {
    if (!row.error) navigate(row.path);
  };
  const pathButtons = breadcrumbs;
  const excluded =
    library && (!!exclude?.includes(path) || !!excludeWithin?.includes(path) || breadcrumbs.some((part) => !!excludeWithin?.includes(part.path)));
  const choosable = writable && !excluded;
  const chosenName = path === rootKey ? rootName : (breadcrumbs.at(-1)?.name ?? rootName);
  return (
    <section className="directory-picker" aria-label={t`Choose directory`}>
      <div className="directory-picker-path">
        <Tooltip title={t`Parent directory`}>
          <span>
            <IconButton
              size="small"
              aria-label={t`Parent directory`}
              disabled={loading || path === rootKey}
              onClick={() => navigate(library ? (breadcrumbs.at(-2)?.path ?? rootKey) : path.split("/").slice(0, -1).join("/"))}
            >
              <ArrowUpward fontSize="small" />
            </IconButton>
          </span>
        </Tooltip>
        <Breadcrumbs
          maxItems={4}
          aria-label={t`Destination path`}
          sx={{
            flex: 1,
            minWidth: 0,
            [`& .${breadcrumbsClasses.ol}`]: { flexWrap: "nowrap" },
            [`& .${breadcrumbsClasses.li}`]: { minWidth: 0 },
            [`& .${buttonClasses.root}`]: {
              minWidth: 0,
              p: "2px 4px",
              fontSize: 13,
              maxWidth: 180,
              overflow: "hidden",
              textOverflow: "ellipsis",
              whiteSpace: "nowrap",
              display: "block",
            },
          }}
        >
          <Button size="small" disabled={loading} aria-current={path === rootKey ? "page" : undefined} onClick={() => navigate(rootKey)}>
            {rootName}
          </Button>
          {pathButtons.map((part) => (
            <Button key={part.path} size="small" disabled={loading} aria-current={part.path === path ? "page" : undefined} onClick={() => navigate(part.path)}>
              {part.name}
            </Button>
          ))}
        </Breadcrumbs>
        {loading && <CircularProgress size={16} aria-label={t`Loading directories`} />}
      </div>
      {error && (
        <Feedback
          severity="error"
          action={
            <Button disabled={loading} onClick={() => void load()}>
              {t`Retry`}
            </Button>
          }
        >
          {error}
        </Feedback>
      )}
      {!loading && !error && writable && excluded && <Alert severity="info">{t`These items are already in this folder or include it.`}</Alert>}
      {!loading && !error && !writable && (
        <Alert severity="info">{library ? t`Files cannot be moved into this folder.` : t`This directory cannot be used as a restore destination.`}</Alert>
      )}
      <List dense aria-label={t`Directories`}>
        {rows.map((row, index) => (
          <ListItemButton
            key={row.error ? `unavailable:${index}` : row.path}
            disabled={loading || !!row.error}
            onDoubleClick={() => descend(row)}
            onKeyDown={(event) => {
              if (event.key === "Enter") {
                event.preventDefault();
                descend(row);
              }
            }}
          >
            <ListItemIcon sx={{ minWidth: 32 }}>{row.error ? <ErrorOutlineOutlined color="error" /> : <FolderOutlined />}</ListItemIcon>
            <ListItemText primary={row.name} secondary={row.error} />
          </ListItemButton>
        ))}
      </List>
      <ActionRow className="directory-picker-actions">
        <Button variant="contained" disabled={loading || !!error || !choosable} onClick={() => onChoose(path, chosenName)}>
          {t`Choose`}
        </Button>
        {onNewDirectory && (
          <Button disabled={loading || !!error || !writable} onClick={() => onNewDirectory(path)}>
            {t`New folder`}
          </Button>
        )}
        <Button
          onClick={() => {
            request.current?.abort();
            onClose();
          }}
        >
          {t`Cancel`}
        </Button>
      </ActionRow>
    </section>
  );
};
