import { plural, t } from "@lingui/core/macro";
import { FileBrowser } from "@/components/file-browser";
import { Fragment, useCallback, useEffect, useId, useMemo, useRef, useState } from "react";
import { toast } from "react-toastify";
import { useNavigate } from "react-router";

import Box from "@mui/material/Box";
import { useMediaQuery, useTheme } from "@mui/material";
import StorageRoundedIcon from "@mui/icons-material/StorageRounded";
import Grid from "@mui/material/Grid";
import { ChonkyActions, ChonkyFileActionData, FileArray, FileContextMenu, FileData, FileList, FileNavbar, FileToolbar } from "@samuelncui/chonky";

import { cli, mediaCli, convertMedia, convertPositions, isArchivePosition, isMediaFile, type MediaFileData, type MediaPositionFileData } from "@/api";
import {
  DeleteMediaAction,
  RenameMediaAction,
  InspectMediaAction,
  ScanMediaAction,
  TrimLibraryAction,
  ImportPositionsAction,
  AdmitMediaInventoryAction,
} from "@/actions";
import { TapeDeviceChoice, diskUsable, soleAvailableDevice } from "@/components/tape-device-choice";
import { useTapeDevices } from "@/components/use-tape-devices";
import { useMediaInspect } from "@/components/media-inspect";
import { HardDiskInspection } from "@/components/hard-disk-choice";
import { MediaKind, type InspectSeriesResponse, maxMediaPositionPageSize } from "@/entity";
import { chonkyI18n, errorMessage, joinFacts, runUIAction } from "@/tools";
import { DirectoryReadError } from "@/components/directory-read-error";
import { MediaInspector } from "@/components/media-inspector";
import { memberStates, parityOnMedia } from "@/components/media-series";
import { DetailDialog, DetailSurface } from "@/components/detail-surface";
import { ListPlaceholder } from "@/components/list-placeholder";
import { useActionDialog } from "@/components/action-dialog";
import { useLibraryAdmission } from "@/components/library-admission";

const isArchiveInventoryEntry = (file: FileData | null | undefined): file is MediaPositionFileData => !!file && typeof file.position?.id === "bigint";

type BrowserPage = { kind: "media"; beforeID?: bigint } | { kind: "positions"; mediaID: string; directory: string; afterPath?: string };

const mediaPageSize = 100n;

// readBrowserPage reads one page of Media or of one Media's Positions and names the page after it.
const readBrowserPage = async (page: BrowserPage): Promise<{ converted: FileArray; next: BrowserPage | null }> => {
  if (page.kind === "media") {
    const reply = await mediaCli.list({
      param: { oneofKind: "list", list: { kinds: [], beforeId: page.beforeID, limit: mediaPageSize, query: "" } },
    }).response;
    return { converted: convertMedia(reply.media), next: reply.hasMore ? { kind: "media", beforeID: reply.media.at(-1)?.id } : null };
  }
  const reply = await mediaCli.listPositions({
    id: BigInt(page.mediaID),
    directory: page.directory,
    health: [],
    limit: positionPageSize,
    afterPath: page.afterPath,
  }).response;
  return {
    converted: convertPositions(reply.positions),
    next: reply.hasMore ? { kind: "positions", mediaID: page.mediaID, directory: page.directory, afterPath: reply.positions.at(-1)?.path } : null,
  };
};
const positionPageSize = BigInt(maxMediaPositionPageSize);

const isSeriesMember = (file: MediaFileData) => !!file.media.seriesId;

/** What removing the selection does; `lost` of its Media series members are kept and marked lost instead. */
const MediaRemovalNotes = ({ media, lost }: { media: MediaFileData[]; lost: number }) => {
  const removed = media.length > lost;
  const wholeSeries = media.filter(isSeriesMember).length > lost;
  return (
    <>
      <p>{media.map((value) => value.name).join(", ")}</p>
      {removed && <p>{t`Archive files are kept. Their inventory records and Media profiles will be removed.`}</p>}
      {lost > 0 && (
        <p>
          {t`${plural(lost, {
            one: "# selected Media belongs to a Media series whose other members stay. It is kept and marked lost, together with its copies and parity shards.",
            other:
              "# selected Media belong to a Media series whose other members stay. They are kept and marked lost, together with their copies and parity shards.",
          })}`}
        </p>
      )}
      {wholeSeries && <p>{t`Every member of a Media series is selected. They are removed with the parity shards and scratch files of that series.`}</p>}
      {removed && media.some((value) => value.media.encryptionKeySaved) && (
        <p>{t`Keys stored in Tape profiles will also be removed. Reading encrypted Tape will depend on a key copy you keep outside YATM.`}</p>
      )}
    </>
  );
};

/** What a listed series member adds to its row: its series, number, state and parity on Media. */
const seriesDetail = ({ media }: MediaFileData, reply?: InspectSeriesResponse): string => {
  const number = String(media.seriesNumber);
  const member = reply?.members.find((value) => value.media?.id === media.id);
  const parity = parityOnMedia(member, reply?.series?.m);
  const unhealthy = member?.unhealthyParityShardCount ?? 0;
  return joinFacts([
    reply?.series?.name ?? t`Media series member`,
    t`series number ${number}`,
    ...memberStates(media),
    ...(member?.parityOnMedia === undefined ? [] : [t`parity on Media ${parity}`]),
    ...(unhealthy > 0
      ? [t`${plural(unhealthy, { one: "# damaged, missing or unreadable parity shard", other: "# damaged, missing or unreadable parity shards" })}`]
      : []),
  ]);
};
const mediaSortActionIds = [ChonkyActions.SortFilesByName.id, ChonkyActions.SortFilesBySize.id, ChonkyActions.SortFilesByDate.id];

const mediaRootID = "0";
const mediaRoot = (): FileData => ({
  id: mediaRootID,
  name: t`Media`,
  isDir: true,
  openable: true,
  selectable: true,
  draggable: false,
  droppable: false,
});

export const useMediaBrowser = (
  scanMedia: (media: MediaFileData) => void,
  inspectMedia: (media: MediaFileData) => void,
  selectFile: (row: MediaFileData | MediaPositionFileData | null) => void,
) => {
  const [files, setFiles] = useState<FileArray>([]);
  const [folderChain, setFolderChain] = useState<FileArray>(() => [mediaRoot()]);
  const [panelLoading, setPanelLoading] = useState<"initial" | "refreshing" | "more" | undefined>("initial");
  const [loadError, setLoadError] = useState("");
  const [series, setSeries] = useState<Record<string, InspectSeriesResponse>>({});
  const loading = useRef(false);
  const request = useRef(0);
  const retryPage = useRef<BrowserPage>({ kind: "media" });
  const { ask, dialog } = useActionDialog();
  const addToLibrary = useLibraryAdmission();

  // Each open reads every page in order, publishing rows as they arrive, so a listing is complete
  // without a manual continuation; a newer request abandons the remaining pages. A publication copies
  // and sorts every listed row, so later pages wait until they are as many as the rows already listed.
  const loadPage = useCallback(async (first: BrowserPage, initial: boolean = false) => {
    const sequence = ++request.current;
    loading.current = true;
    retryPage.current = first;
    setLoadError("");
    setPanelLoading(initial ? "initial" : "refreshing");
    const seriesIDs = new Set<bigint>();
    let page: BrowserPage | null = first;
    let append = false;
    let unpublished: FileArray = [];
    let published = 0;
    try {
      while (page) {
        const { converted, next } = await readBrowserPage(page);
        if (sequence !== request.current) return;
        unpublished = unpublished.concat(converted);
        if (!next || unpublished.length >= published) {
          const appended = append;
          const rows = unpublished;
          setFiles((current) => (appended ? [...current.filter(Boolean), ...rows] : rows));
          published += rows.length;
          unpublished = [];
          append = true;
        }
        if (next) setPanelLoading("more");
        page = next;
        for (const file of converted) if (isMediaFile(file) && isSeriesMember(file)) seriesIDs.add(file.media.seriesId);
      }
      // One read per series, not per member; a failed one leaves its rows with what the list reported.
      void (async () => {
        for (const id of seriesIDs) {
          const reply = await mediaCli.inspectSeries({ id }).response.catch(() => undefined);
          if (sequence !== request.current) return;
          if (reply) setSeries((current) => ({ ...current, [String(id)]: reply }));
        }
      })();
    } catch (error) {
      if (sequence !== request.current) return;
      const message = errorMessage(error, t`Could not read Media`);
      setFiles([]);
      setLoadError(message);
    } finally {
      if (sequence === request.current) {
        loading.current = false;
        setPanelLoading(undefined);
      }
    }
  }, []);

  const openFolder = useCallback(
    async (target: FileData) => {
      if (target.id === mediaRootID) {
        setFolderChain([mediaRoot()]);
        setFiles([]);
        await loadPage({ kind: "media" }, true);
        return;
      }

      let mediaID = String(target.id);
      let directory = "";
      const separator = mediaID.indexOf(":");
      if (separator >= 0) {
        directory = mediaID.slice(separator + 1);
        mediaID = mediaID.slice(0, separator);
      }
      setFolderChain((current) => {
        const index = current.findIndex((folder) => folder?.id === target.id);
        return index >= 0 ? current.slice(0, index + 1) : [...current, target];
      });
      setFiles([]);
      await loadPage({ kind: "positions", mediaID, directory }, true);
    },
    [loadPage],
  );

  useEffect(() => {
    void openFolder(mediaRoot());
    return () => {
      request.current += 1;
      loading.current = false;
    };
  }, [openFolder]);

  const onFileAction = useCallback(
    (data: ChonkyFileActionData) => {
      switch (data.id) {
        case ChonkyActions.OpenFiles.id: {
          // A recorded file has no bytes to open: the list selects it and the panel details it.
          const file = data.payload.targetFile ?? data.payload.files[0];
          if (!file?.isDir) return;
          selectFile(null);
          runUIAction(() => openFolder(file), t`Open Media folder failed`);
          return;
        }
        case ChonkyActions.ChangeSelection.id: {
          const selected = data.state.selectedFiles.length === 1 ? data.state.selectedFiles[0] : undefined;
          selectFile(selected && (isMediaFile(selected) || isArchivePosition(selected)) ? selected : null);
          return;
        }
        case RenameMediaAction.id: {
          const selected = (data.state.selectedFilesForAction ?? data.state.selectedFiles).filter(isMediaFile);
          if (selected.length !== 1) {
            toast.info(t`Select one Media.`);
            return;
          }
          const [target] = selected;
          ask({
            title: t`Rename Media`,
            confirmLabel: t`Rename`,
            input: { label: t`Name`, defaultValue: target.name },
            onConfirm: async (name) => {
              const reply = await mediaCli.rename({ id: BigInt(target.id), name }).response;
              if (!reply.media) return;
              // The renamed row replaces the listed one and the detail panel reads it again.
              const [renamed] = convertMedia([reply.media]);
              setFiles((current) => current.map((file) => (file?.id === renamed.id ? renamed : file)));
              selectFile(renamed);
            },
          });
          return;
        }
        case DeleteMediaAction.id: {
          const media = data.state.selectedFilesForAction.filter(isMediaFile);
          if (media.length === 0) return;
          const ids = media.map((value) => BigInt(value.id));
          runUIAction(
            async () => {
              // Only the server knows whether the selection holds every member of a series.
              const lost = media.some(isSeriesMember) ? Number((await mediaCli.delete({ ids, dryrun: true }).response).lostMediaCount) : 0;
              ask({
                title: t`Remove Media from Library?`,
                confirmLabel: t`Remove`,
                danger: true,
                children: <MediaRemovalNotes media={media} lost={lost} />,
                onConfirm: async () => {
                  await mediaCli.delete({ ids, dryrun: false }).response;
                  selectFile(null);
                  void openFolder(mediaRoot());
                },
              });
            },
            t`Could not check the selected Media`,
          );
          return;
        }
        case InspectMediaAction.id:
        case ScanMediaAction.id:
        case AdmitMediaInventoryAction.id: {
          const selected = (data.state.selectedFilesForAction ?? data.state.selectedFiles).filter(isMediaFile);
          if (selected.length !== 1) {
            toast.info(t`Select one Media.`);
            return;
          }
          const handlers: Record<string, (media: MediaFileData) => void> = {
            [InspectMediaAction.id]: inspectMedia,
            [ScanMediaAction.id]: scanMedia,
            [AdmitMediaInventoryAction.id]: (media) => void addToLibrary({ positionIds: [], mediaId: media.media.id }, media.media.identity),
          };
          handlers[data.id](selected[0]);
          return;
        }
        case TrimLibraryAction.id:
          ask({
            title: t`Clean up Library?`,
            confirmLabel: t`Clean up`,
            danger: true,
            children: <p>{t`Remove unreferenced inventory and files without originals or saved versions. Physical files are kept.`}</p>,
            onConfirm: async () => {
              await cli.trim({ trimFile: true, trimPosition: true, dryrun: false }).response;
              toast.success(t`Library cleaned up`);
              selectFile(null);
              void openFolder(mediaRoot());
            },
          });
          return;
        case ImportPositionsAction.id: {
          const selected = data.state.selectedFilesForAction.filter(isArchiveInventoryEntry);
          if (selected.length === 0) return;
          const owner = folderChain[1] as MediaFileData | undefined;
          if (owner) void addToLibrary({ positionIds: selected.map((file) => file.position.id) }, owner.media.identity);
          return;
        }
      }
    },
    [inspectMedia, openFolder, scanMedia, selectFile, ask, addToLibrary, folderChain],
  );

  const rows = useMemo(
    () =>
      files.map((file) =>
        isMediaFile(file) && isSeriesMember(file)
          ? { ...file, details: [...(file.details ?? []), seriesDetail(file, series[String(file.media.seriesId)])] }
          : file,
      ),
    [files, series],
  );

  // The Media whose rows the list currently shows: the row under the Media root, which stays the
  // Position's Media however deep the list browsed.
  const media = folderChain.length > 1 ? (folderChain[1] as MediaFileData | undefined) : undefined;
  // Chonky sorts only the rows supplied to it, so sorting an incomplete page misstates the order
  // of the directory. All converted rows are visible; only Position folders mix files and dirs.
  const incompleteListing = !!panelLoading || !!loadError;
  const disableDefaultFileActions = [
    ChonkyActions.ToggleHiddenFiles.id,
    ...(folderChain.length === 1 || incompleteListing ? [ChonkyActions.ToggleShowFoldersFirst.id] : []),
    ...(incompleteListing ? mediaSortActionIds : []),
    ...(incompleteListing ? [ChonkyActions.SelectAllFiles.id] : []),
  ];
  return {
    medium: media,
    browserProps: {
      files: rows,
      folderChain,
      onFileAction,
      fileActions: [
        InspectMediaAction,
        ScanMediaAction,
        AdmitMediaInventoryAction,
        ImportPositionsAction,
        RenameMediaAction,
        DeleteMediaAction,
        TrimLibraryAction,
      ],
      disableDefaultFileActions,
      doubleClickDelay: 300,
      i18n: chonkyI18n,
    },
    listProps: {
      // The initial read publishes its own placeholder instead of the empty list Chonky draws for
      // it; a continuation keeps its rows and Chonky's unobtrusive indicator.
      loading: panelLoading === "initial" ? undefined : panelLoading,
      loadingLabel: panelLoading === "more" ? t`Loading more Media…` : t`Loading Media…`,
      emptyPlaceholder: loadError ? (
        <DirectoryReadError error={loadError} onRetry={() => loadPage(retryPage.current, true)} />
      ) : panelLoading ? (
        <ListPlaceholder loading label={folderChain.length > 1 ? t`Reading this folder…` : t`Reading Media…`} />
      ) : folderChain.length > 1 ? (
        <ListPlaceholder label={t`This folder is empty`} />
      ) : (
        <ListPlaceholder label={t`No Media yet`} />
      ),
    },
    refresh: () => {
      selectFile(null);
      return openFolder(mediaRoot());
    },
    dialog,
  };
};

export const InspectMediaDialog = ({ media, onClose }: { media: MediaFileData; onClose: () => void }) => {
  const inspection = useMediaInspect();
  const { inspect, reset } = inspection;
  const isDisc = media.media.kind === MediaKind.DISC;
  const isVolume = media.media.kind === MediaKind.VOLUME;
  const inspectKind = isVolume ? MediaKind.VOLUME : isDisc ? MediaKind.DISC : MediaKind.TAPE;
  const {
    devices,
    loading: devicesLoading,
    error: devicesError,
    load: loadDevices,
    refresh,
    reset: resetDevices,
  } = useTapeDevices(undefined, isVolume ? "volume" : isDisc ? "disc" : "tape");
  const [device, setDevice] = useState("");
  const titleId = useId();
  const theme = useTheme();
  const fullScreen = useMediaQuery(theme.breakpoints.down("sm"));
  const mediaName = media.name;

  useEffect(() => {
    resetDevices();
    setDevice("");
    reset();
    if (!isVolume && media.media.kind !== MediaKind.TAPE && media.media.kind !== MediaKind.DISC) return;
    void (async () => {
      const listed = await loadDevices();
      // A Hard disk is always chosen explicitly; a lone drive is inspected at once.
      const available = listed && !isVolume ? soleAvailableDevice(listed) : "";
      if (!available) return;
      setDevice(available);
      await inspect(inspectKind, available);
    })();
  }, [inspect, reset, resetDevices, loadDevices, media.media, isVolume, inspectKind]);

  const refreshDevices = async () => {
    const listed = await refresh();
    if (listed && !listed.some((value) => value.device === device && (isVolume ? diskUsable(value) : !value.busy))) {
      setDevice("");
      reset();
    }
  };
  const inspectDevice = (value: string) =>
    runUIAction(() => inspect(inspectKind, value), isVolume ? t`Inspect Volume failed` : isDisc ? t`Inspect Disc failed` : t`Inspect Tape failed`);
  const selectDevice = (value: string) => {
    setDevice(value);
    reset();
    if (value) inspectDevice(value);
  };

  return (
    <DetailDialog open onClose={onClose} maxWidth="sm" fullWidth fullScreen={fullScreen} aria-labelledby={titleId}>
      <DetailSurface title={t`Properties of ${mediaName}`} titleId={titleId} icon={<StorageRoundedIcon fontSize="small" />} onClose={onClose}>
        {(media.media.kind === MediaKind.TAPE || isDisc || isVolume) && (
          <>
            <TapeDeviceChoice
              devices={devices}
              loading={devicesLoading}
              value={device}
              disc={isDisc}
              volume={isVolume}
              onChange={selectDevice}
              onRefresh={refreshDevices}
            />
            {devicesError && <Feedback severity="error">{devicesError}</Feedback>}
          </>
        )}
        <HardDiskInspection choice={{ inspection, retry: () => void inspectDevice(device) }} />
      </DetailSurface>
    </DetailDialog>
  );
};

export const MediaBrowser = () => {
  const navigate = useNavigate();
  const [inspectTarget, setInspectTarget] = useState<MediaFileData | null>(null);
  const [selection, setSelection] = useState<MediaFileData | MediaPositionFileData | null>(null);
  const scanMedia = useCallback((media: MediaFileData) => navigate(`/scan?media=${media.id}`), [navigate]);
  const inspectMedia = useCallback((media: MediaFileData) => setInspectTarget(media), []);
  const selectFile = useCallback((row: MediaFileData | MediaPositionFileData | null) => setSelection(row), []);
  const { browserProps, listProps, medium, dialog: mediaDialog, refresh } = useMediaBrowser(scanMedia, inspectMedia, selectFile);

  return (
    <Fragment>
      {mediaDialog}
      <Box className="browser-box">
        <Grid className="browser-container" container columnSpacing={2}>
          <Grid component="section" aria-label={t`Media browser`} className="browser" size={7}>
            <FileBrowser instanceId="media" {...browserProps} clearSelectionOnOutsideClick={false}>
              <FileNavbar />
              <FileToolbar />
              <FileList {...listProps} />
              <FileContextMenu />
            </FileBrowser>
          </Grid>
          <Grid className="browser" size={5}>
            <MediaInspector selection={selection} media={medium} onResolved={() => runUIAction(refresh, t`Could not refresh Media`)} />
          </Grid>
        </Grid>
      </Box>
      {inspectTarget && <InspectMediaDialog media={inspectTarget} onClose={() => setInspectTarget(null)} />}
    </Fragment>
  );
};
import { Feedback } from "@/components/feedback";
