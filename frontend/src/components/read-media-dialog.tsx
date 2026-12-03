import { t } from "@lingui/core/macro";
import { SettingsSection } from "@/components/settings-page";
import { isLtfsFormat, tapeFormatOf } from "@/components/tape-format";
import { Feedback } from "@/components/feedback";
import { Fragment, useContext, useEffect, useRef, useState, type FormEvent } from "react";
import { Alert, Button, Dialog, DialogActions, DialogContent, DialogContentText, DialogTitle, MenuItem, TextField } from "@mui/material";
import { mediaCli } from "@/api";
import { type Media, MediaKind, type ReadMediaTarget, type InspectDeviceResponse } from "@/entity";
import { MediaInspectResult, useMediaInspect } from "@/components/media-inspect";
import { HardDiskInspection, useHardDiskChoice } from "@/components/hard-disk-choice";
import { ScriptGroupSelect } from "@/components/script-group-select";
import { deviceTarget } from "@/components/scan-device-select";
import { TapeDeviceChoice, diskUsable, soleAvailableDevice, DeviceInspectionResult } from "@/components/tape-device-choice";
import { useTapeDevices } from "@/components/use-tape-devices";
import { mediaKindLabel } from "@/media-kind";
import { tapeEncryption } from "@/components/media-inspector";
import { RefreshContext } from "./job-list-state";
import { errorMessage, runUIAction } from "@/tools";

type Backend = "tape" | "volume" | "disc";

export const ReadMediaDialog = ({ mediaIDs, onRead }: { mediaIDs: bigint[]; onRead: (target: ReadMediaTarget) => Promise<void> }) => {
  const refresh = useContext(RefreshContext);
  const [open, setOpen] = useState(false);
  const [backend, setBackend] = useState<Backend>("volume");
  const [media, setMedia] = useState<Media[]>([]);
  const [device, setDevice] = useState("");
  const [deviceReport, setDeviceReport] = useState<InspectDeviceResponse | null>(null);
  const [submitting, setSubmitting] = useState(false);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");
  const tapeDevices = useTapeDevices();
  const discDevices = useTapeDevices(undefined, "disc");
  const volumeDevices = useTapeDevices(undefined, "volume");
  const { devices } = tapeDevices;
  const inspection = useMediaInspect();
  // The Hard disk is chosen apart from the drive, which Tape and Disc share.
  const volume = useHardDiskChoice(volumeDevices);
  const request = useRef(0);
  const deviceRequest = useRef(0);
  useEffect(() => {
    const pending = request;
    return () => {
      pending.current++;
    };
  }, []);
  const volumes = media.filter((value) => value.kind === MediaKind.VOLUME);
  const tapes = media.filter((value) => value.kind === MediaKind.TAPE);
  const discs = media.filter((value) => value.kind === MediaKind.DISC);
  const candidates = backend === "volume" ? volumes : backend === "disc" ? discs : tapes;
  const kindCount = [volumes, tapes, discs].filter((list) => list.length > 0).length;

  // Every open, close and successful read starts from no Media, device or inspection choice.
  const resetChoices = () => {
    tapeDevices.reset();
    discDevices.reset();
    volume.reset();
    setMedia([]);
    setDevice("");
    setDeviceReport(null);
    inspection.reset();
  };
  const dismiss = () => {
    request.current++;
    setOpen(false);
    setBackend("volume");
    resetChoices();
  };
  const show = async () => {
    const current = ++request.current;
    setOpen(true);
    setLoading(true);
    setError("");
    resetChoices();
    try {
      if (!mediaIDs.length) throw new Error(t`This Job has no pending Media.`);
      const mediaReply = await mediaCli.list({ param: { oneofKind: "ids", ids: { ids: mediaIDs } } }).response;
      if (current !== request.current) return;
      const required = mediaReply.media.filter((value) => mediaIDs.includes(value.id));
      if (mediaIDs.some((id) => !required.some((value) => value.id === id))) throw new Error(t`Required Media is missing from the Library.`);
      const pendingVolumes = required.filter((value) => value.kind === MediaKind.VOLUME);
      const hasTape = required.some((value) => value.kind === MediaKind.TAPE);
      const hasDisc = required.some((value) => value.kind === MediaKind.DISC);
      if (!pendingVolumes.length && !hasTape && !hasDisc) throw new Error(t`This Job has no supported Media.`);
      setMedia(required);
      const first: Backend = pendingVolumes.length ? "volume" : hasTape ? "tape" : "disc";
      setBackend(first);
      if (pendingVolumes.length) {
        await volumeDevices.load();
        if (current !== request.current) return;
      }
      if (hasTape) {
        const listed = await tapeDevices.load();
        if (current !== request.current) return;
        const available = listed ? soleAvailableDevice(listed) : "";
        if (first === "tape" && available) {
          setDevice(available);
          void inspectTape(
            available,
            required.filter((value) => value.kind === MediaKind.TAPE),
          );
        }
      }
      if (hasDisc) {
        const listed = await discDevices.load();
        if (current !== request.current) return;
        const available = listed ? soleAvailableDevice(listed) : "";
        if (first === "disc" && available) setDevice(available);
      }
    } catch (error) {
      if (current === request.current) setError(errorMessage(error, t`Could not load archive storage`));
    } finally {
      if (current === request.current) setLoading(false);
    }
  };
  const close = () => {
    if (!submitting) dismiss();
  };
  const submit = async () => {
    if (!canSubmit) return;
    setSubmitting(true);
    try {
      // The target names no Media: the server selects the pending one from the loaded medium's own identity.
      await onRead(deviceTarget({ kind: backend, device: backend === "volume" ? volume.device : device }, volume.scriptGroup.value));
      dismiss();
      runUIAction(refresh, t`Media reading started, but the Job list could not refresh`);
    } catch (error) {
      setError(errorMessage(error, t`Could not start restore`));
    } finally {
      setSubmitting(false);
    }
  };
  const matchedVolume = volumes.find((value) => value.id === volume.inspection.reply?.media?.id && value.identity === volume.inspection.reply.identity);
  // The readinfo adapter identifies an LTFS and a tar Tape alike; the inspected identity must be a required Tape.
  const matchedTape = tapes.find((value) => value.id === inspection.reply?.media?.id && value.identity === inspection.reply.identity);
  const tapeMatches = matchedTape !== undefined;
  const matchedEncryption = matchedTape ? tapeEncryption(matchedTape) : undefined;
  // A tar read also shows the drive's details, which tell whether a planned read order applies.
  const showDeviceDetails = tapes.some((value) => !isLtfsFormat(tapeFormatOf(value)));
  // Both inspections hold the drive without waiting, so the device details follow the cartridge's.
  const inspectTape = async (nextDevice: string, choices = tapes) => {
    if (!nextDevice) return;
    const inspectionSequence = ++deviceRequest.current;
    const sequence = request.current;
    await inspection.inspect(MediaKind.TAPE, nextDevice);
    if (!choices.some((value) => !isLtfsFormat(tapeFormatOf(value)))) return;
    if (sequence !== request.current || inspectionSequence !== deviceRequest.current) return;
    try {
      const reply = await mediaCli.inspectDevice({ device: nextDevice }).response;
      if (sequence === request.current && inspectionSequence === deviceRequest.current) setDeviceReport(reply);
    } catch (reason) {
      if (sequence === request.current && inspectionSequence === deviceRequest.current) setError(errorMessage(reason, t`Could not inspect device`));
    }
  };
  const refreshDevices = async () => {
    const current = request.current;
    const listed = await (backend === "disc" ? discDevices : tapeDevices).refresh();
    if (!listed || current !== request.current) return;
    if (!listed.some((value) => value.device === device && !value.busy)) {
      deviceRequest.current++;
      setDevice("");
      setDeviceReport(null);
      inspection.reset();
    }
  };
  const discReady = !discDevices.loading && !!discDevices.devices?.some((value) => value.device === device && !value.busy);
  const canSubmit =
    !loading &&
    !submitting &&
    (backend === "volume"
      ? !volumeDevices.loading &&
        !!volumeDevices.devices?.some((value) => value.device === volume.device && diskUsable(value)) &&
        !!matchedVolume &&
        !volume.inspection.loading &&
        !!volume.scriptGroup.value
      : backend === "disc"
        ? discReady
        : !tapeDevices.loading && devices?.some((value) => value.device === device && !value.busy) && tapeMatches && !inspection.loading);

  return (
    <Fragment>
      <Button size="small" disabled={open || submitting} onClick={show}>
        {t`Choose archive storage to read`}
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
          <DialogTitle>{t`Restore from archive storage`}</DialogTitle>
          <DialogContent>
            {error && <Feedback severity="error">{error}</Feedback>}
            {loading && <p role="status">{t`Loading required Media…`}</p>}
            {!loading &&
              (backend === "disc" || candidates.length === 1) &&
              candidates.map((value) => (
                <p key={value.id.toString()}>
                  <strong>
                    {mediaKindLabel(value.kind)}: {value.name || value.identity}
                  </strong>
                  {value.name && <span className="product-muted"> · {value.identity}</span>}
                </p>
              ))}
            {!loading && kindCount > 1 && (
              <TextField
                select
                required
                disabled={submitting}
                margin="normal"
                label={t`Storage type`}
                fullWidth
                value={backend}
                onChange={(event) => {
                  const selected = event.target.value as Backend;
                  // A device belongs to one kind's list, so each kind starts without one.
                  deviceRequest.current++;
                  setDevice("");
                  setDeviceReport(null);
                  inspection.reset();
                  volume.select("");
                  setBackend(selected);
                  if (selected === "disc") {
                    const available = soleAvailableDevice(discDevices.devices ?? []);
                    if (available) setDevice(available);
                    return;
                  }
                  if (selected === "volume") return;
                  const available = soleAvailableDevice(devices ?? []);
                  if (selected === "tape" && available) {
                    setDevice(available);
                    void inspectTape(available);
                  }
                }}
              >
                {tapes.length > 0 && <MenuItem value="tape">{t`Tape`}</MenuItem>}
                {discs.length > 0 && <MenuItem value="disc">{t`Disc`}</MenuItem>}
                {volumes.length > 0 && <MenuItem value="volume">{t`Volume`}</MenuItem>}
              </TextField>
            )}
            {!loading &&
              media.length > 0 &&
              (backend === "volume" ? (
                <Fragment>
                  <DialogContentText>{t`Connect the required Hard disk and select it.`}</DialogContentText>
                  <TapeDeviceChoice
                    volume
                    devices={volumeDevices.devices}
                    loading={volumeDevices.loading}
                    value={volume.device}
                    disabled={submitting}
                    onRefresh={volume.refresh}
                    onChange={volume.select}
                  />
                  {volumeDevices.error && <Feedback severity="error">{volumeDevices.error}</Feedback>}
                  <ScriptGroupSelect
                    groups={volumeDevices.scriptGroups}
                    value={volume.scriptGroup.value}
                    disabled={submitting}
                    onChange={volume.scriptGroup.choose}
                  />
                  <HardDiskInspection choice={volume} disabled={submitting} />
                  {volume.inspection.reply && !volume.inspection.loading && !matchedVolume && (
                    <Feedback severity="error">{t`The connected Hard disk does not hold this Job’s required Media.`}</Feedback>
                  )}
                </Fragment>
              ) : backend === "disc" ? (
                <Fragment>
                  <DialogContentText>{t`Insert the required Disc and select its device.`}</DialogContentText>
                  <TapeDeviceChoice
                    disc
                    devices={discDevices.devices}
                    loading={discDevices.loading}
                    value={device}
                    disabled={submitting}
                    onRefresh={refreshDevices}
                    onChange={setDevice}
                  />
                  {discDevices.error && <Feedback severity="error">{discDevices.error}</Feedback>}
                </Fragment>
              ) : (
                <Fragment>
                  <DialogContentText>{t`Load the required Tape and select its drive.`}</DialogContentText>
                  <TapeDeviceChoice
                    devices={devices}
                    loading={tapeDevices.loading}
                    value={device}
                    disabled={submitting}
                    onRefresh={refreshDevices}
                    onChange={(value) => {
                      setDevice(value);
                      inspection.reset();
                      setDeviceReport(null);
                      void inspectTape(value);
                    }}
                  />
                  {tapeDevices.error && <Feedback severity="error">{tapeDevices.error}</Feedback>}
                  <Alert severity="info">
                    {[
                      t`Encryption is handled by the configured Encrypt script using the saved Media profile.`,
                      matchedEncryption && t`Encryption: ${matchedEncryption}.`,
                    ]
                      .filter(Boolean)
                      .join(" ")}
                  </Alert>
                  <MediaInspectResult {...inspection} />
                  {showDeviceDetails && deviceReport && (
                    <SettingsSection title={t`Device details`} collapsible>
                      <DeviceInspectionResult reply={deviceReport} />
                    </SettingsSection>
                  )}
                  {inspection.reply?.identity && !tapeMatches && (
                    <Feedback severity="error">{t`The inserted Tape does not match this Job’s required Media.`}</Feedback>
                  )}
                </Fragment>
              ))}
          </DialogContent>
          <DialogActions>
            <Button type="submit" disabled={!canSubmit}>
              {t`Start restore`}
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
