import { t } from "@lingui/core/macro";
import { Feedback } from "@/components/feedback";
import { useCallback, useEffect, useRef, useState } from "react";
import { useNavigate } from "react-router";
import {
  Button,
  Card,
  Checkbox,
  CircularProgress,
  FormControlLabel,
  IconButton,
  List,
  ListItem,
  ListItemText,
  MenuItem,
  Stack,
  TextField,
  Typography,
} from "@mui/material";
import Close from "@mui/icons-material/Close";
import { mediaCli, locationCli, scanJobCli } from "@/api";
import { FileScope, FileSelection, Location, MediaKind, PreviewPolicy, ScanJobSpec, ScanResultPolicy, ScanSignaturePolicy } from "@/entity";
import { errorMessage } from "@/tools";
import { type InitialScan, type ScanOptions } from "./scan-input";
import { resultForSource } from "./scan-preferences";
import { LocationSearchSelect } from "./catalog-search-select";
import { deviceTarget, parseDeviceKey, ScanDeviceSelect, type ScanDevice } from "./scan-device-select";
import { emptyTapeRead, ScanTapeReadFields, tapeReadComplete, tapeReadProfile, type TapeReadInput } from "./scan-tape-read";
import { MediaInspectResult, useMediaInspect } from "./media-inspect";
import { useScriptGroup } from "./script-group-select";
import { useTapeDevices } from "./use-tape-devices";
import { PreviewPolicySelect, usePreviewGeneration } from "./preview-policy-select";
import { ScanSelectionDialog } from "./scan-selection-dialog";
import { scanSelectionKey, type ScanSelectionEntry } from "./scan-selection";
import { ActionRow } from "./action-row";
import { SettingsSection } from "./settings-page";

type ScanTarget =
  | { kind: "location"; location: Location | null; partial: boolean; entries: ScanSelectionEntry[] }
  | { kind: "files"; entries: ScanSelectionEntry[] }
  // hint is the kind of Media the user started from, before a device is chosen.
  | { kind: "device"; device: ScanDevice | null; hint?: ScanDevice["kind"] };

const emptyTarget = (kind: ScanTarget["kind"]): ScanTarget => {
  if (kind === "location") return { kind, location: null, partial: false, entries: [] };
  if (kind === "device") return { kind, device: null };
  return { kind, entries: [] };
};

// The server derives both rules from the Media capabilities: a Tape reads sequentially, so it
// generates no Previews, and Tapes and Discs keep no signature cache, so they are read completely.
function previewAvailable(target: ScanTarget) {
  return target.kind !== "device" || target.device?.kind !== "tape";
}
const readsCompletely = (target: ScanTarget) => target.kind === "device" && !!target.device && target.device.kind !== "volume";

// All entry points submit through this conversion; labels never become identities.
// `tapeRead` is given only for a Tape the Library has no record of; `scriptGroup` only for a Hard disk.
export function scanRequest(target: ScanTarget, options: ScanOptions, tapeRead?: TapeReadInput, scriptGroup?: string) {
  if (target.kind === "device") {
    const volume = target.device?.kind === "volume";
    const device = target.device ? deviceTarget(target.device, scriptGroup) : undefined;
    if (device && target.device?.kind === "tape" && tapeRead) device.profile = tapeReadProfile(tapeRead);
    return ScanJobSpec.create({
      target: device,
      signaturePolicy: volume ? options.signaturePolicy : ScanSignaturePolicy.UNSPECIFIED,
      previewPolicy: previewAvailable(target) ? options.previewPolicy : PreviewPolicy.NONE,
      writeSignatureCache: volume ? options.writeSignatureCache : undefined,
    });
  }
  const selections = target.kind === "files" || (target.kind === "location" && target.partial) ? target.entries.map((entry) => entry.selection) : [];
  if (target.kind === "location" && !target.partial && target.location) {
    selections.push(
      FileSelection.create({
        target: { oneofKind: "location", location: { locationId: target.location.id, path: "" } },
        scope: FileScope.ALL,
      }),
    );
  }
  return ScanJobSpec.create({
    selections,
    signaturePolicy: options.signaturePolicy,
    resultPolicy: options.resultPolicy,
    previewPolicy: previewAvailable(target) ? options.previewPolicy : PreviewPolicy.NONE,
    writeSignatureCache: options.writeSignatureCache,
  });
}

const removeLabel = (path: string) => t`Remove ${path}`;

export const ScanForm = ({ initial }: { initial: InitialScan }) => {
  const navigate = useNavigate();
  const [target, setTarget] = useState<ScanTarget>(() => {
    const source = initial.target;
    if (source.kind === "files") return source;
    if (source.kind === "device") return { kind: "device", device: parseDeviceKey(source.id) };
    return emptyTarget(source.kind === "media" ? "device" : source.kind);
  });
  const [options, setOptions] = useState(initial.options);
  const [error, setError] = useState(initial.error);
  const [loadingTarget, setLoadingTarget] = useState((initial.target.kind === "location" || initial.target.kind === "media") && !!initial.target.id);
  const [tapeRead, setTapeRead] = useState<TapeReadInput>(initial.tapeRead ?? emptyTapeRead);
  const list = useTapeDevices(t`Could not load devices`, "media");
  const inspection = useMediaInspect();
  const [choosing, setChoosing] = useState(false);
  const [busy, setBusy] = useState(false);
  const submitting = useRef(false);
  const lookup = useRef<AbortController | null>(null);
  const active = useRef(true);
  useEffect(() => {
    active.current = true;
    return () => {
      active.current = false;
    };
  }, []);
  useEffect(() => {
    const source = initial.target;
    if (source.kind === "files" || source.kind === "device" || !source.id) return;
    const controller = new AbortController();
    lookup.current = controller;
    const load = async () => {
      if (source.kind === "location") {
        const location = (await locationCli.get({ id: BigInt(source.id) }, { abort: controller.signal }).response).location;
        if (controller.signal.aborted) return;
        if (!location || String(location.id) !== source.id) throw new Error(t`The selected Location is unavailable. Choose a Location.`);
        setTarget({ kind: "location", location, partial: false, entries: [] });
        return;
      }
      const reply = await mediaCli.list({ param: { oneofKind: "ids", ids: { ids: [BigInt(source.id)] } } }, { abort: controller.signal }).response;
      if (controller.signal.aborted) return;
      const media = reply.media.find((item) => String(item.id) === source.id);
      if (!media || ![MediaKind.TAPE, MediaKind.VOLUME, MediaKind.DISC].includes(media.kind)) {
        const mediaID = source.id;
        throw new Error(t`Media ${mediaID} is no longer available. Choose a device.`);
      }
      // A Tape or Disc is read in a drive and a Volume on a Hard disk, which the user chooses.
      setTarget({ kind: "device", device: null, hint: media.kind === MediaKind.TAPE ? "tape" : media.kind === MediaKind.DISC ? "disc" : "volume" });
    };
    void load()
      .catch((failure) => {
        if (!controller.signal.aborted) setError(errorMessage(failure, t`Could not load selected source`));
      })
      .finally(() => {
        if (!controller.signal.aborted) setLoadingTarget(false);
      });
    return () => controller.abort();
  }, [initial]);

  const changeTarget = (next: ScanTarget) => {
    lookup.current?.abort();
    setLoadingTarget(false);
    setTarget(next);
    setOptions((current) => ({ ...current, resultPolicy: resultForSource(next.kind, current.resultPolicy) }));
    setError("");
  };
  const update = (patch: Partial<ScanOptions>) => setOptions((current) => ({ ...current, ...patch }));
  const setEntries = (entries: ScanSelectionEntry[]) => {
    setTarget((current) => (current.kind === "device" ? current : { ...current, entries }));
    setError("");
  };
  // A Tape drive's loaded cartridge or a Hard disk is inspected when it is chosen. Without a Library
  // record the user supplies how to read a Tape; with one, nothing more is asked or sent. A Hard disk's
  // inspection recommends its Script group.
  const inspectable = target.kind === "device" && target.device && target.device.kind !== "disc" ? target.device : null;
  const inspectedKind = inspectable?.kind === "volume" ? MediaKind.VOLUME : MediaKind.TAPE;
  const inspectedDevice = inspectable?.device ?? "";
  const tapeDevice = inspectable?.kind === "tape" ? inspectedDevice : "";
  const { inspect, reset: resetInspection } = inspection;
  const inspectDevice = useCallback(() => void inspect(inspectedKind, inspectedDevice), [inspect, inspectedKind, inspectedDevice]);
  useEffect(() => {
    if (inspectedDevice) inspectDevice();
    else resetInspection();
  }, [inspectedDevice, inspectDevice, resetInspection]);
  const inspected = !!tapeDevice && !inspection.loading && !inspection.error && !!inspection.reply;
  const unrecorded = inspected && !!inspection.reply?.identity && !inspection.reply.media;
  const scriptGroup = useScriptGroup(list.scriptGroups, inspectable?.kind === "volume" ? inspection.reply?.recommendedScriptGroup : "", initial.scriptGroup);
  const { reset: resetScriptGroup } = scriptGroup;
  const chooseDevice = useCallback(
    (device: ScanDevice) => {
      setTarget({ kind: "device", device });
      resetScriptGroup();
      setError("");
    },
    [resetScriptGroup],
  );
  const tapeReady = !unrecorded || tapeReadComplete(tapeRead);
  const selectedRange = target.kind === "files" || (target.kind === "location" && target.partial);
  const entries = target.kind === "device" ? [] : target.entries;
  const canPreview = previewAvailable(target);
  const generation = usePreviewGeneration();
  const complete = readsCompletely(target);
  // A complete read of Media without a signature cache, and cache-only reuse, write no cache entry;
  // the remembered choice stays for other sources.
  const cacheApplies = !complete && options.signaturePolicy !== ScanSignaturePolicy.KNOWN_ONLY;
  const ready =
    !loadingTarget &&
    tapeReady &&
    !entries.some((entry) => entry.unavailableReason) &&
    (options.previewPolicy === PreviewPolicy.NONE || (canPreview && generation.available)) &&
    (target.kind === "device"
      ? !!target.device && (target.device.kind !== "volume" || !!scriptGroup.value)
      : target.kind === "files"
        ? entries.length > 0
        : !!target.location && (!target.partial || entries.length > 0));
  const priorityLabel = String(initial.priority);
  const entryCount = entries.length;
  const submit = async () => {
    if (submitting.current || !ready) return;
    submitting.current = true;
    setBusy(true);
    setError("");
    try {
      const spec = scanRequest(target, options, unrecorded ? tapeRead : undefined, scriptGroup.value);
      const reply = await scanJobCli.create({ priority: initial.priority ?? 1n, spec }).response;
      if (!reply.job) throw new Error(t`Job was not returned`);
      if (active.current) navigate(`/jobs/${reply.job.id}`);
    } catch (failure) {
      if (active.current) setError(errorMessage(failure, t`Could not create scan`));
    } finally {
      if (active.current) setBusy(false);
      submitting.current = false;
    }
  };
  return (
    <div className="job-create-page">
      <div className="short-form-page">
        <Card className="job-create-card">
          {initial.priority !== undefined && (
            <Feedback severity="info">{t`Review the original selections and options, then submit to create a new Job. Priority: ${priorityLabel}.`}</Feedback>
          )}
          {initial.creationReason && <Feedback severity="warning">{initial.creationReason}</Feedback>}
          <TextField
            select
            label={t`Source`}
            value={target.kind}
            disabled={busy}
            onChange={(event) => changeTarget(emptyTarget(event.target.value as ScanTarget["kind"]))}
          >
            <MenuItem value="location">{t`Location`}</MenuItem>
            <MenuItem value="files">{t`Files`}</MenuItem>
            <MenuItem value="device">{t`Device`}</MenuItem>
          </TextField>
          {target.kind === "location" && (
            <>
              <LocationSearchSelect
                value={target.location}
                disabled={busy}
                onChange={(location) => changeTarget({ kind: "location", location, partial: false, entries: [] })}
              />
              <TextField
                select
                label={t`Scope`}
                value={target.partial ? "selected" : "all"}
                disabled={busy || loadingTarget || !target.location}
                onChange={(event) => setTarget({ ...target, partial: event.target.value === "selected" })}
              >
                <MenuItem value="all">{t`Entire Location`}</MenuItem>
                <MenuItem value="selected">{t`Selected files and folders`}</MenuItem>
              </TextField>
            </>
          )}
          {target.kind === "device" && !loadingTarget && (
            <ScanDeviceSelect value={target.device} hint={target.hint} list={list} scriptGroup={scriptGroup} disabled={busy} onChange={chooseDevice} />
          )}
          {!!inspectedDevice && (
            <>
              <MediaInspectResult reply={inspection.reply} loading={inspection.loading} error={inspection.error} />
              {inspection.error && (
                <div>
                  <Button disabled={busy} onClick={inspectDevice}>
                    {t`Retry`}
                  </Button>
                </div>
              )}
              {unrecorded && <ScanTapeReadFields value={tapeRead} disabled={busy} onChange={setTapeRead} />}
            </>
          )}
          {loadingTarget && (
            <Stack direction="row" role="status" sx={{ gap: 1, alignItems: "center" }}>
              <CircularProgress size={16} />
              <Typography variant="body2">{t`Loading source…`}</Typography>
            </Stack>
          )}
          {selectedRange && (
            <>
              <Stack direction="row" sx={{ alignItems: "center", gap: 1 }}>
                <Typography variant="body2" sx={{ flex: 1 }}>
                  {entryCount === 1 ? t`${entryCount} selected root` : t`${entryCount} selected roots`}
                </Typography>
                <Button disabled={busy || loadingTarget} onClick={() => setChoosing(true)}>
                  {t`Edit selection`}
                </Button>
                <Button disabled={busy || !entries.length} onClick={() => setEntries([])}>
                  {t`Clear`}
                </Button>
              </Stack>
              {!!entries.length && (
                <List dense aria-label={t`Selected roots`} sx={{ maxHeight: 220, overflowY: "auto", py: 0 }}>
                  {entries.map((entry, index) => (
                    <ListItem
                      key={`${scanSelectionKey(entry)}:${index}`}
                      secondaryAction={
                        <IconButton disabled={busy} aria-label={removeLabel(entry.path)} onClick={() => setEntries(entries.filter((_, at) => at !== index))}>
                          <Close fontSize="small" />
                        </IconButton>
                      }
                    >
                      <ListItemText
                        primary={entry.name}
                        secondary={[entry.path, entry.unavailableReason].filter(Boolean).join(" · ")}
                        slotProps={{ primary: { noWrap: true }, secondary: { noWrap: true, title: entry.path } }}
                      />
                    </ListItem>
                  ))}
                </List>
              )}
            </>
          )}
          {target.kind === "device" ? (
            <Typography variant="body2" color="text.secondary">
              {t`The Scan reads the medium and compares it with the Library. Nothing changes until you review the result and apply it.`}
            </Typography>
          ) : (
            <TextField
              select
              label={t`Results`}
              helperText={
                options.resultPolicy === ScanResultPolicy.REPORT_ONLY
                  ? t`Does not publish Library or inventory changes. Selected reads and Preview generation still run.`
                  : undefined
              }
              disabled={busy}
              value={options.resultPolicy}
              onChange={(event) => update({ resultPolicy: Number(event.target.value) })}
            >
              <MenuItem value={ScanResultPolicy.REPORT_ONLY}>{t`View results only`}</MenuItem>
              <MenuItem value={ScanResultPolicy.PUBLISH_ORIGINALS}>{t`Update Library originals`}</MenuItem>
            </TextField>
          )}
          <PreviewPolicySelect
            generation={generation}
            value={options.previewPolicy}
            disabled={busy || (!canPreview && options.previewPolicy === PreviewPolicy.NONE)}
            onChange={(previewPolicy) => update({ previewPolicy })}
            helperText={!canPreview ? t`Not supported on Tape` : undefined}
          />
          <SettingsSection
            title={t`Advanced`}
            collapsible
            hasError={!!error}
            description={[
              complete || options.signaturePolicy === ScanSignaturePolicy.FORCE_READ
                ? t`Read every file`
                : options.signaturePolicy === ScanSignaturePolicy.FILL_MISSING
                  ? t`Read new and changed files`
                  : t`Reuse known signatures only`,
              !cacheApplies || options.writeSignatureCache ? "" : t`No signature cache`,
            ]
              .filter(Boolean)
              .join(" · ")}
          >
            {complete ? (
              <Typography variant="body2" color="text.secondary">
                {t`Tapes and Discs keep no signature cache, so the Scan reads and checks every file.`}
              </Typography>
            ) : (
              <TextField
                select
                label={t`Signatures`}
                value={options.signaturePolicy}
                disabled={busy}
                onChange={(event) => update({ signaturePolicy: Number(event.target.value) })}
              >
                <MenuItem value={ScanSignaturePolicy.KNOWN_ONLY}>{t`Reuse known signatures only`}</MenuItem>
                <MenuItem value={ScanSignaturePolicy.FILL_MISSING}>{t`Read new and changed files`}</MenuItem>
                <MenuItem value={ScanSignaturePolicy.FORCE_READ}>{t`Read every file`}</MenuItem>
              </TextField>
            )}
            <FormControlLabel
              control={
                <Checkbox
                  disabled={busy || !cacheApplies}
                  checked={cacheApplies && options.writeSignatureCache}
                  onChange={(_, writeSignatureCache) => update({ writeSignatureCache })}
                />
              }
              label={t`Write signature cache`}
            />
            <Typography variant="body2" color="text.secondary">
              {t`Stores each read file's signature in an extended attribute so later reads can reuse it. File content is unchanged.`}
            </Typography>
          </SettingsSection>
          {!complete && options.signaturePolicy === ScanSignaturePolicy.KNOWN_ONLY && options.previewPolicy !== PreviewPolicy.NONE && (
            <Feedback
              severity="info"
              action={
                <Button disabled={busy} onClick={() => update({ signaturePolicy: ScanSignaturePolicy.FILL_MISSING })}>
                  {t`Read new and changed files`}
                </Button>
              }
            >
              {t`Preview generation skips files whose signatures are unknown. Read new and changed files to include them.`}
            </Feedback>
          )}
          {!canPreview && options.previewPolicy !== PreviewPolicy.NONE && (
            <Feedback severity="error">{t`A Tape cannot generate Previews. Choose another device or turn Previews off.`}</Feedback>
          )}
          {entries.some((entry) => entry.unavailableReason) && (
            <Feedback severity="error">{t`Some selected entries are unavailable. Remove them or select them again before starting.`}</Feedback>
          )}
          {error && <Feedback severity="error">{error}</Feedback>}
          <ActionRow className="job-create-actions">
            <Button variant="contained" disabled={busy || !ready} onClick={() => void submit()}>
              {busy ? t`Creating…` : t`Start scan`}
            </Button>
          </ActionRow>
          {choosing && target.kind !== "device" && (
            <ScanSelectionDialog
              entries={entries}
              location={target.kind === "location" ? (target.location ?? undefined) : undefined}
              onClose={() => setChoosing(false)}
              onChoose={(next) => {
                setEntries(next);
                setChoosing(false);
              }}
            />
          )}
        </Card>
      </div>
    </div>
  );
};
