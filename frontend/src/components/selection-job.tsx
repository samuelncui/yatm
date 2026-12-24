import { t } from "@lingui/core/macro";
import { FileBrowser } from "@/components/file-browser";
import { SettingsSection } from "@/components/settings-page";
import { Feedback } from "@/components/feedback";
import { lazy, Suspense, useCallback, useEffect, useId, useRef, useState } from "react";
import { useLocation, useNavigate, useSearchParams } from "react-router";
import { Alert, Box, Button, Checkbox, Dialog, DialogActions, DialogContent, DialogTitle, FormControlLabel, MenuItem, Stack, TextField } from "@mui/material";
import {
  ChonkyActions,
  FileContextMenu,
  FileList,
  FileNavbar,
  FileToolbar,
  defineFileAction,
  type ChonkyFileActionData,
  type FileBrowserHandle,
  type FileData,
} from "@samuelncui/chonky";
import { archiveJobCli, filesCli, restoreJobCli } from "@/api";
import {
  ArchiveJobSpec,
  FileScope,
  FileSelection,
  FileVersion,
  EntryKind,
  PreviewPolicy,
  RestoreJobSpec,
  type CreateArchiveJobRequest,
  type CreateRestoreJobRequest,
} from "@/entity";
import { RefreshListAction } from "@/actions";
import { useFileBrowser } from "@/components/use-file-browser";
import { RestoreDestinationPicker, type RestoreTarget } from "@/components/restore-destination";
import { PreviewPolicySelect, usePreviewGeneration } from "@/components/preview-policy-select";
import { ChooseVersionDialog } from "@/components/version-picker";
import { ToobarInfo } from "@/components/toolbarInfo";
import { SelectionWaitlist, waitlistRootID } from "@/components/selection-waitlist";
import { canAddFileToSelection, loadRestoreVersionEntry, selectionEntriesForFiles, type SelectionEntry as Entry } from "@/components/selection-waitlist-state";
import { followRestorePolicy, restoreCutoff, type RestorePolicy } from "@/components/restore-version-policy";
import { errorMessage, runUIAction } from "@/tools";
import { libraryDirectoryReference } from "@/components/files-browser";

import { useSelections } from "@/state/react";
import { CloseSeriesFields, useCloseSeries } from "./close-series-fields";
import { SelectionJobRecreate, type SelectionCreation } from "./selection-job-recreate";
import { parseTargetMediaCount } from "./archive-preferences";
import { useLatestCreation } from "./latest-creation";

const AddSelection = defineFileAction({ id: "add_job_selection", requiresSelection: true, button: { name: "Add to list", toolbar: true, contextMenu: true } });
type SelectionKind = "archive" | "restore";
const kindLabel = (kind: SelectionKind) =>
  kind === "archive" ? t({ message: "Archive", context: "Job kind" }) : t({ message: "Restore", context: "Job kind" });
const RestoreTimePicker = lazy(() => import("@/components/restore-time-picker"));

export const SelectionJobPage = ({ kind }: { kind: SelectionKind }) => {
  const route = useLocation();
  const params = new URLSearchParams(route.search);
  const id = params.get("recreate");
  const closing = params.get("close_series") ?? "";
  return id !== null ? (
    <SelectionJobRecreate key={route.key} kind={kind} id={id}>
      {(initial) => <SelectionJobForm kind={kind} initial={initial} />}
    </SelectionJobRecreate>
  ) : (
    <NewSelectionJob key={`${kind}:${closing}`} kind={kind} />
  );
};

type LatestCreation = { kind: "archive"; request: CreateArchiveJobRequest } | { kind: "restore"; request: CreateRestoreJobRequest };
const loadLatestArchive = async (signal: AbortSignal): Promise<LatestCreation | undefined> => {
  const { request } = await archiveJobCli.getCreation({ id: 0n, latest: true }, { abort: signal }).response;
  return request && { kind: "archive", request };
};
const loadLatestRestore = async (signal: AbortSignal): Promise<LatestCreation | undefined> => {
  const { request } = await restoreJobCli.getCreation({ id: 0n, latest: true }, { abort: signal }).response;
  return request && { kind: "restore", request };
};

/** A new Job's form starts its options from the most recently created Job of its kind. */
const NewSelectionJob = ({ kind }: { kind: SelectionKind }) => {
  const latest = useLatestCreation(kind === "archive" ? loadLatestArchive : loadLatestRestore);
  // The form reads its starting options once, so it mounts when the read settles.
  if (!latest.settled) return null;
  return <SelectionJobForm kind={kind} last={latest.value} />;
};

const SelectionJobForm = ({ kind, initial, last }: { kind: SelectionKind; initial?: SelectionCreation; last?: LatestCreation }) => {
  // Recreate keeps the original Job's options; a new Job starts from the last created one's.
  const lastArchive = !initial && last?.kind === "archive" ? last.request : undefined;
  const lastRestore = !initial && last?.kind === "restore" ? last.request.spec : undefined;
  const navigate = useNavigate();
  const location = useLocation();
  const [params] = useSearchParams();
  // An Archive can close a Media series instead of archiving the selection: the series page and Recreate open it that way.
  const closeParam = params.get("close_series") ?? "";
  const closeInitial =
    initial?.kind === "archive" ? initial.request.spec?.closeSeriesId : kind === "archive" && /^[1-9]\d*$/.test(closeParam) ? BigInt(closeParam) : undefined;
  const closeSeries = useCloseSeries(closeInitial);
  const [closing, setClosing] = useState(closeInitial !== undefined);
  const { entries, revision, setEntries, versionPolicy, setVersionPolicy, merge, submitted } = useSelections(kind);
  const consentKey = JSON.stringify([entries.map((entry) => entry.key), versionPolicy, revision]);
  const [skipConsent, setSkipConsent] = useState(initial?.kind === "restore" && initial.request.spec?.skipUnmatchedVersions ? consentKey : "");
  const cutoff = restoreCutoff(versionPolicy);
  const validPolicy = kind !== "restore" || versionPolicy.mode === "latest" || cutoff !== undefined;
  const [busy, setBusy] = useState(false);
  const [configuring, setConfiguring] = useState(closeInitial !== undefined);
  const creationTitleID = useId();
  const submitting = useRef(false);
  const [error, setError] = useState("");
  const [previewPolicy, setPreviewPolicy] = useState<PreviewPolicy>(
    // A Recreate keeps an unrecorded policy unset, so the form asks for one.
    initial?.kind === "archive" ? initial.request.previewPolicy : lastArchive?.previewPolicy || PreviewPolicy.NONE,
  );
  const validPreview = [PreviewPolicy.NONE, PreviewPolicy.MISSING_ONLY, PreviewPolicy.REGENERATE_ALL].includes(previewPolicy);
  const generation = usePreviewGeneration(kind === "archive" && configuring && !closing);
  const [force, setForce] = useState(initial?.kind === "archive" ? initial.request.forceRehash : !!lastArchive?.forceRehash);
  const [writeSignatureCache, setWriteSignatureCache] = useState(
    (initial?.kind === "archive" ? initial.request.spec : lastArchive?.spec)?.writeSignatureCache ?? true,
  );
  // A Restore chooses the Media files it reads and the restored files separately.
  const [restoreCache, setRestoreCache] = useState(() => {
    const spec = initial?.kind === "restore" ? initial.request.spec : lastRestore;
    return { source: spec?.writeSourceSignatureCache ?? true, target: spec?.writeTargetSignatureCache ?? true };
  });
  // An empty target Media count is off.
  const [targetMedia, setTargetMedia] = useState(String((initial?.kind === "archive" ? initial.request.spec : lastArchive?.spec)?.targetMediaCount ?? ""));
  const targetMediaCount = kind === "archive" ? parseTargetMediaCount(targetMedia) : undefined;
  const validTarget = kind !== "archive" || targetMedia.trim() === "" || targetMediaCount !== undefined;
  const [destination, setDestination] = useState<RestoreTarget | undefined>(initial?.destination);
  const [destinationError, setDestinationError] = useState(initial?.destinationError ?? "");
  const chooseDestination = useCallback((target: RestoreTarget) => {
    setDestination(target);
    setDestinationError("");
  }, []);
  const destinationID = destination ? String(destination.location.id) : "";
  const destinationPath = destination?.path ?? "";
  const [allowDamagedCopies, setAllowDamagedCopies] = useState(initial?.kind === "restore" && !!initial.request.spec?.allowDamagedCopies);
  const priority = initial?.request.priority ?? 1n;
  const priorityLabel = String(priority);
  const unavailable = entries.some((entry) => !!entry.unavailableReason);
  const [choosing, setChoosing] = useState<Entry & { resolvedVersion?: FileVersion }>();
  const browserRef = useRef<FileBrowserHandle>(null);
  const refreshRef = useRef<() => Promise<void>>(async () => {});
  const refresh = useCallback(() => refreshRef.current(), []);
  const ignoreLocate = useCallback(() => {}, []);
  const browser = useFileBrowser(
    browserRef,
    `selection-browser:${kind}`,
    refresh,
    undefined,
    ignoreLocate,
    undefined,
    undefined,
    kind === "restore" ? FileScope.SAVED : FileScope.DEFAULT,
  );
  useEffect(() => {
    refreshRef.current = browser.refresh;
  }, [browser.refresh]);
  const initialVersion = params.get("version_id");
  useEffect(() => {
    if (initial || kind !== "restore" || !initialVersion || !/^[1-9]\d*$/.test(initialVersion)) return;
    let active = true;
    runUIAction(
      async () => {
        const reply = await filesCli.getVersion({ id: BigInt(initialVersion) }).response;
        if (!active) return;
        if (!reply.version) throw new Error(t`This saved version no longer exists.`);
        const entry = await loadRestoreVersionEntry(reply.version);
        if (active) merge([entry]);
      },
      t`Could not add saved version`,
    );
    return () => {
      active = false;
    };
  }, [initial, initialVersion, kind, merge]);
  useEffect(() => {
    const selected = location.state?.selections as { selection: FileSelection; name: string; path: string; fileID?: string; isDir?: boolean }[] | undefined;
    if (initial || kind !== "archive" || !selected) return;
    let active = true;
    runUIAction(
      async () => {
        const additions: Entry[] = [];
        for (const entry of selected) {
          const id = entry.selection.target.oneofKind === "library" ? entry.selection.target.library.fileId : entry.fileID ? BigInt(entry.fileID) : undefined;
          if (id === undefined) {
            additions.push({ ...entry, key: FileSelection.toJsonString(entry.selection) });
            continue;
          }
          const reply = (await filesCli.get({ reference: libraryDirectoryReference(String(id)) }).response).detail;
          if (!reply) throw new Error(t`File details are unavailable.`);
          const path = reply.organization?.path ?? reply.entry?.name ?? "";
          additions.push({
            ...entry,
            key: FileSelection.toJsonString(entry.selection),
            name: reply.entry?.name ?? t`Library`,
            target: path,
            isDir: reply.entry?.kind === EntryKind.DIRECTORY,
            path: entry.selection.target.oneofKind === "library" ? path || t`Library` : entry.path,
          });
        }
        if (!active) return;
        merge(additions);
        navigate(location.pathname, { replace: true, state: null });
      },
      t`Could not load selected files`,
    );
    return () => {
      active = false;
    };
  }, [initial, kind, location.state, location.pathname, merge, navigate]);

  const addFiles = async (files: FileData[]) => {
    if (browser.loadError || files.some((file) => !canAdd(file))) return;
    setBusy(true);
    setError("");
    try {
      merge(await selectionEntriesForFiles(kind, files, browser.scope, browser.source?.kind === "location" ? browser.source.name : t`Library`));
    } catch (error) {
      setError(errorMessage(error, t`Could not add selection`));
    } finally {
      setBusy(false);
    }
  };
  const action = (data: ChonkyFileActionData) => {
    if (busy) return;
    if (data.id === ChonkyActions.MoveFiles.id) {
      if (data.payload.sourceInstanceId === `select-${kind}` && data.payload.destination.id === waitlistRootID(kind)) void addFiles(data.payload.files);
      return;
    }
    if (data.id === AddSelection.id) {
      void addFiles(data.state.selectedFilesForAction);
      return;
    }
    if ([ChonkyActions.OpenFiles.id, ChonkyActions.ChangeSelection.id, RefreshListAction.id].includes(data.id)) browser.browserProps.onFileAction(data);
  };
  const skipUnmatchedVersions = skipConsent === consentKey;
  const create = async () => {
    if (submitting.current || !canCreate) return;
    submitting.current = true;
    setBusy(true);
    setError("");
    try {
      const selections = entries.flatMap((entry) => (entry.selection ? [entry.selection] : []));
      const archiveRequest = closing
        ? { priority, spec: ArchiveJobSpec.create({ closeSeriesId: closeSeries.seriesID }), previewPolicy: PreviewPolicy.NONE, forceRehash: false }
        : {
            priority,
            spec: ArchiveJobSpec.create({ selections, writeSignatureCache, targetMediaCount }),
            previewPolicy,
            forceRehash: previewPolicy !== PreviewPolicy.NONE && force,
          };
      const reply =
        kind === "archive"
          ? await archiveJobCli.create(archiveRequest).response
          : await restoreJobCli.create({
              priority,
              spec: RestoreJobSpec.create({
                selections,
                fileVersionIds: entries.flatMap((entry) => (entry.version ? [entry.version.id] : entry.versionID ? [BigInt(entry.versionID)] : [])),
                destination: { locationId: BigInt(destinationID), path: destinationPath },
                allowDamagedCopies,
                versionPolicy: { beforeAtNs: cutoff },
                skipUnmatchedVersions,
                writeSourceSignatureCache: restoreCache.source,
                writeTargetSignatureCache: restoreCache.target,
              }),
            }).response;
      if (!reply.job) throw new Error(t`Job was not returned. Check Jobs before retrying.`);
      // Closing a series uses no file, so the selection stays for the next Archive.
      if (!closing) submitted(revision);
      navigate(`/jobs/${reply.job.id}`);
    } catch (error) {
      setError(errorMessage(error, t`Could not create job`));
    } finally {
      setBusy(false);
      submitting.current = false;
    }
  };
  const selectionReady =
    validPolicy &&
    validTarget &&
    entries.length > 0 &&
    (kind !== "archive" || (validPreview && (previewPolicy === PreviewPolicy.NONE || generation.available))) &&
    !unavailable &&
    (kind !== "restore" || !!destinationID);
  const canCreate = !busy && (closing ? closeSeries.seriesID !== undefined : selectionReady);
  const configure = (closeOne: boolean) => {
    setClosing(closeOne);
    setError("");
    setConfiguring(true);
  };
  const canAdd = (file: FileData | null) => canAddFileToSelection(kind, file);
  return (
    <Box className="browser-box selection-job-page">
      <div className="selection-job-workspace">
        <Stack component="section" className="selection-browser" spacing={1.5}>
          {initial && (
            <Feedback severity="info">{t`Review the original selections and options, then submit to create a new Job. Priority: ${priorityLabel}.`}</Feedback>
          )}
          {initial?.reason && <Feedback severity="warning">{initial.reason}</Feedback>}
          {unavailable && <Feedback severity="error">{t`Some selected entries are unavailable. Remove them or select them again before preparing.`}</Feedback>}
          {error && !configuring && <Feedback severity="error">{error}</Feedback>}
          <FileBrowser
            ref={browserRef}
            {...browser.browserProps}
            files={browser.files.map((file) => (file ? { ...file, draggable: !busy && canAdd(file), droppable: false } : null))}
            folderChain={browser.browserProps.folderChain?.map((file) => (file ? { ...file, droppable: false } : null))}
            instanceId={`select-${kind}`}
            onFileAction={action}
            disableDragAndDrop={!!browser.loadError}
            fileActions={
              browser.loadError ? [RefreshListAction] : [{ ...AddSelection, fileFilter: canAdd }, ChonkyActions.ToggleHiddenFiles, RefreshListAction]
            }
          >
            <FileNavbar rootContent={browser.selector} />
            <FileToolbar layout="inline" {...browser.toolbarProps}>
              {!browser.browserProps.hideToolbarInfo && <ToobarInfo files={browser.files} measurement={browser.measurement} />}
            </FileToolbar>
            <FileList {...browser.listProps} />
            <FileContextMenu />
          </FileBrowser>
        </Stack>
        <section className="selection-todo" aria-label={kind === "archive" ? t`Archive selection` : t`Restore selection`}>
          <SelectionWaitlist
            kind={kind}
            label={kindLabel(kind)}
            entries={entries}
            cutoff={cutoff}
            busy={busy}
            onClear={() => setEntries([])}
            onRemove={(keys) => setEntries((current) => current.filter((entry) => !keys.has(entry.key)))}
            onChooseVersion={(entry, version) => setChoosing({ ...entry, resolvedVersion: version })}
            footer={
              <div className="selection-submit">
                <Button variant="contained" disabled={busy || !entries.length} onClick={() => configure(false)}>
                  {kindLabel(kind)}…
                </Button>
                {kind === "archive" && (
                  <Button disabled={busy} onClick={() => configure(true)}>
                    {t`Close a Media series…`}
                  </Button>
                )}
              </div>
            }
          />
        </section>
      </div>
      <Dialog
        open={configuring}
        keepMounted
        fullWidth
        maxWidth="sm"
        aria-labelledby={creationTitleID}
        onClose={() => {
          if (!submitting.current) setConfiguring(false);
        }}
      >
        <DialogTitle id={creationTitleID}>{closing ? t`Close a Media series` : kindLabel(kind)}</DialogTitle>
        <DialogContent dividers>
          <Stack spacing={2}>
            {closing ? (
              <CloseSeriesFields close={closeSeries} disabled={busy} />
            ) : kind === "restore" ? (
              <>
                <TextField
                  select
                  fullWidth
                  label={t`Versions`}
                  value={versionPolicy.mode}
                  disabled={busy}
                  onChange={(event) => setVersionPolicy((current) => ({ ...current, mode: event.target.value as RestorePolicy["mode"], cutoff: undefined }))}
                >
                  <MenuItem value="latest">{t`Latest saved version`}</MenuItem>
                  <MenuItem value="before">{t`Latest archive at or before…`}</MenuItem>
                </TextField>
                {versionPolicy.mode === "before" && (
                  <Suspense fallback={<Box role="status">{t`Loading date picker…`}</Box>}>
                    <RestoreTimePicker
                      value={versionPolicy.date}
                      disabled={busy}
                      onChange={(date) => setVersionPolicy((current) => ({ ...current, date, cutoff: undefined }))}
                      error={!validPolicy}
                    />
                  </Suspense>
                )}
                {entries.some((entry) => entry.version) && (
                  <Button disabled={busy} onClick={() => setEntries(followRestorePolicy)}>
                    {t`Apply current policy to all`}
                  </Button>
                )}
                <RestoreDestinationPicker value={destination} onChange={chooseDestination} disabled={busy} last={lastRestore?.destination} />
                {destinationError && <Feedback severity="error">{destinationError}</Feedback>}
                <FormControlLabel
                  control={
                    <Checkbox
                      checked={skipUnmatchedVersions}
                      disabled={busy || cutoff === undefined}
                      onChange={(_, checked) => setSkipConsent(checked ? consentKey : "")}
                    />
                  }
                  label={t`Skip items with no version matching this policy`}
                />
                <span>{t`Without this, preparation fails when an item has no matching version. Requires a "Latest archive at or before" date.`}</span>
                <SettingsSection
                  title={t`Advanced`}
                  collapsible
                  description={
                    [
                      allowDamagedCopies && t`Damaged copies allowed`,
                      !restoreCache.source && t`No signature cache on Media`,
                      !restoreCache.target && t`No signature cache on restored files`,
                    ]
                      .filter(Boolean)
                      .join(" · ") || undefined
                  }
                >
                  <FormControlLabel
                    control={<Checkbox checked={allowDamagedCopies} disabled={busy} onChange={(_, checked) => setAllowDamagedCopies(checked)} />}
                    label={t`Allow damaged copies`}
                  />
                  <FormControlLabel
                    control={
                      <Checkbox
                        checked={restoreCache.source}
                        disabled={busy}
                        onChange={(_, source) => setRestoreCache((current) => ({ ...current, source }))}
                      />
                    }
                    label={t`Write signature cache onto Media`}
                  />
                  <span>{t`Writes an extended attribute; file content is unchanged. A Restore from a Tape or Disc leaves the Media unchanged.`}</span>
                  <FormControlLabel
                    control={
                      <Checkbox
                        checked={restoreCache.target}
                        disabled={busy}
                        onChange={(_, target) => setRestoreCache((current) => ({ ...current, target }))}
                      />
                    }
                    label={t`Write signature cache onto restored files`}
                  />
                  <span>{t`Writes an extended attribute; file content is unchanged.`}</span>
                </SettingsSection>
                {allowDamagedCopies && (
                  <Alert severity="warning">
                    {t`Damaged copies allowed. Complete damaged output may be retained for recovery. It is not a verified saved version.`}
                  </Alert>
                )}
              </>
            ) : (
              <Stack spacing={2}>
                <TextField
                  fullWidth
                  label={t`Target Media count`}
                  value={targetMedia}
                  disabled={busy}
                  error={!validTarget}
                  slotProps={{ htmlInput: { inputMode: "numeric" } }}
                  onChange={(event) => setTargetMedia(event.target.value)}
                  helperText={
                    validTarget
                      ? t`Optional. Content already on this many Media or more is skipped. Files whose current content is not confirmed are archived normally.`
                      : t`Enter a whole number of at least 1, or leave it empty.`
                  }
                />
                <PreviewPolicySelect generation={generation} value={previewPolicy} onChange={setPreviewPolicy} disabled={busy} />
                {!validPreview && <Feedback severity="warning">{t`Choose a Preview option before preparing.`}</Feedback>}
                {previewPolicy !== PreviewPolicy.NONE && (
                  <SettingsSection title={t`Advanced Preview`} collapsible description={force ? t`Source hashes will be rechecked` : undefined}>
                    <FormControlLabel
                      control={<Checkbox checked={force} disabled={busy} onChange={(_, checked) => setForce(checked)} />}
                      label={t`Recheck source hashes for previews`}
                    />
                  </SettingsSection>
                )}
                <SettingsSection title={t`Advanced`} collapsible description={writeSignatureCache ? undefined : t`No signature cache`}>
                  <FormControlLabel
                    control={<Checkbox checked={writeSignatureCache} disabled={busy} onChange={(_, checked) => setWriteSignatureCache(checked)} />}
                    label={t`Write signature cache`}
                  />
                  <span>{t`Writes an extended attribute; file content is unchanged.`}</span>
                </SettingsSection>
              </Stack>
            )}
            {error && <Feedback severity="error">{error}</Feedback>}
            {unavailable && !closing && (
              <Feedback severity="error">{t`Some selected entries are unavailable. Remove them or select them again before preparing.`}</Feedback>
            )}
          </Stack>
        </DialogContent>
        <DialogActions>
          <Button variant="contained" disabled={!canCreate} onClick={() => void create()}>
            {busy ? t`Preparing…` : kind === "archive" ? t`Prepare archive` : t`Prepare restore`}
          </Button>
          <Button disabled={busy} onClick={() => setConfiguring(false)}>
            {t`Cancel`}
          </Button>
        </DialogActions>
      </Dialog>
      {choosing?.fileID && (
        <ChooseVersionDialog
          file={{ id: choosing.fileID, libraryFileID: BigInt(choosing.fileID), name: choosing.name }}
          selectedVersion={choosing.version ?? choosing.resolvedVersion}
          cutoff={cutoff}
          allowDamagedCopies={allowDamagedCopies}
          onClose={() => setChoosing(undefined)}
          onChoose={async (version) => {
            const next = await loadRestoreVersionEntry(version);
            setEntries((current) => [
              ...current.filter(
                (entry) => entry.key !== choosing.key && entry.key !== next.key && !(entry.selection && !entry.isDir && entry.fileID === next.fileID),
              ),
              next,
            ]);
          }}
        />
      )}
      {browser.dialog}
    </Box>
  );
};
