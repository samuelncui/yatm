import { t } from "@lingui/core/macro";
import { useEffect, useRef, useState } from "react";

import { mediaCli } from "@/api";
import { changedCompressionFields, concreteCompressionError, resolveCompression } from "@/components/compression-options";
import {
  ArchiveWriteMode,
  CompressionOptions,
  DeviceSettings,
  Media,
  MediaKind,
  SettingsGroup,
  TarFormat,
  ArchiveMediaTarget,
  type InspectDeviceResponse,
  defaultTapeFormat,
} from "@/entity";
import { useMediaInspect } from "@/components/media-inspect";
import { getSettingsGroup } from "@/components/settings-editor";
import { soleAvailableDevice } from "@/components/tape-device-choice";
import { isTapeBarcode, tapeFormatOf, tapeProfileFor } from "@/components/tape-format";
import { builtInTarFormat, validateConcreteTarFormat } from "@/components/tar-format";
import { useTapeDevices } from "@/components/use-tape-devices";
import { errorMessage } from "@/tools";

type TapeForm = {
  device: string;
  barcode: string;
  name: string;
  mode: ArchiveWriteMode;
  format: string;
  options: TarFormat;
  compression: CompressionOptions;
};
const emptyTapeForm = (): TapeForm => ({
  device: "",
  barcode: "",
  name: "",
  mode: ArchiveWriteMode.UNSPECIFIED,
  format: defaultTapeFormat,
  options: { ...builtInTarFormat },
  compression: resolveCompression(undefined, undefined),
});

export type ArchiveTape = ReturnType<typeof useArchiveTape>;

/**
 * The Tape choice of the Archive Media dialog: devices with their saved write defaults, the drive
 * and cartridge inspections, the form and whether it can start a write. `opening` is the dialog's
 * initial read, which also blocks the Tape choice; `onError` reports to the dialog's shared error.
 * `formatOnly` (a Job that closes a Media series) writes only an unregistered Tape, by FORMAT.
 */
export const useArchiveTape = ({ opening, onError, formatOnly }: { opening: boolean; onError: (message: string) => void; formatOnly: boolean }) => {
  const devicesFailure = t`Could not load Tape devices or defaults`;
  const tapeDevices = useTapeDevices(devicesFailure);
  const [defaults, setDefaults] = useState<DeviceSettings | null>(null);
  const [defaultsError, setDefaultsError] = useState("");
  const [refreshing, setRefreshing] = useState(false);
  const [form, setForm] = useState<TapeForm>(emptyTapeForm);
  const [registered, setRegistered] = useState<Media | undefined>();
  const [deviceReport, setDeviceReport] = useState<InspectDeviceResponse | null>(null);
  const [checking, setChecking] = useState(false);
  const [confirmation, setConfirmation] = useState("");
  const [checkedBarcode, setCheckedBarcode] = useState("");
  const [checkedMode, setCheckedMode] = useState(ArchiveWriteMode.UNSPECIFIED);
  const [checkedOptions, setCheckedOptions] = useState<TarFormat | undefined>();
  const checkingBarcode = useRef("");
  const inspection = useMediaInspect();
  const { reply: inspected, inspect, reset: resetInspection } = inspection;
  const request = useRef(0);
  const deviceRequest = useRef(0);
  const formatEdited = useRef(false);
  const editedOptions = useRef<Partial<TarFormat>>({});
  const editedCompression = useRef<Partial<CompressionOptions>>({});
  useEffect(() => {
    const current = request;
    const currentDevice = deviceRequest;
    return () => {
      current.current++;
      currentDevice.current++;
    };
  }, []);

  const inspectTape = async (device: string, identity?: string) => {
    const sequence = ++deviceRequest.current;
    onError("");
    const reply = await inspect(MediaKind.TAPE, device, identity);
    if (!reply || sequence !== deviceRequest.current) return;
    if (identity && reply.identity && reply.identity !== identity) {
      const inspectedIdentity = reply.identity;
      onError(t`Tape barcode does not match the inspected identity: requested ${identity}, inspected ${inspectedIdentity}.`);
      return;
    }
    setRegistered(reply.media);
    const existingFormat = tapeFormatOf(reply.media);
    const continued = reply.media && !formatOnly;
    setForm((current) => ({
      ...current,
      device,
      barcode: reply.identity || identity || "",
      name: reply.media?.name ?? current.name,
      mode: continued
        ? existingFormat === "ltfs_v1"
          ? ArchiveWriteMode.APPEND
          : ArchiveWriteMode.UNSPECIFIED
        : reply.identity || identity
          ? ArchiveWriteMode.FORMAT
          : ArchiveWriteMode.UNSPECIFIED,
      format: continued ? existingFormat : current.format,
    }));
  };
  const findRegistered = async (barcode: string) => {
    let afterId = 0n;
    for (;;) {
      const reply = await mediaCli.list({ param: { oneofKind: "list", list: { kinds: [MediaKind.TAPE], query: barcode, limit: 100n, afterId } } }).response;
      const found = reply.media.find((value) => value.identity === barcode && value.kind === MediaKind.TAPE);
      if (found || !reply.hasMore) return found;
      const next = reply.media.at(-1)?.id;
      if (next === undefined || next <= afterId) throw new Error(t`Tape Media page did not advance.`);
      afterId = next;
    }
  };
  /**
   * Inspects the drive passively. With a barcode and action, the server also answers whether that tar
   * write, with the form's record options for FORMAT, can start.
   */
  const inspectRaw = async (device: string, barcode?: string, mode = ArchiveWriteMode.UNSPECIFIED, options = form.options) => {
    const sequence = ++deviceRequest.current;
    checkingBarcode.current = barcode ?? "";
    setChecking(true);
    onError("");
    const tarOptions = mode === ArchiveWriteMode.FORMAT ? options : undefined;
    const compression = form.compression;
    const writeTarget: ArchiveMediaTarget | undefined =
      barcode && mode !== ArchiveWriteMode.UNSPECIFIED
        ? {
            kind: MediaKind.TAPE,
            device,
            mode,
            identity: barcode,
            name: "",
            profile: tarOptions ? tapeProfileFor("tar_pax_v1", tarOptions) : undefined,
            compression,
            scriptGroup: "",
          }
        : undefined;
    try {
      const [report, existing] = await Promise.all([
        mediaCli.inspectDevice({ device, writeTarget }).response,
        barcode ? findRegistered(barcode) : Promise.resolve(undefined),
      ]);
      if (sequence !== deviceRequest.current) return;
      setDeviceReport(report);
      setCheckedBarcode(barcode ?? "");
      setCheckedMode(writeTarget ? mode : ArchiveWriteMode.UNSPECIFIED);
      setCheckedOptions(tarOptions);
      setRegistered(existing);
      if (existing) {
        setForm((current) => (current.mode === ArchiveWriteMode.APPEND ? { ...current, format: tapeFormatOf(existing), name: existing.name } : current));
      }
    } catch (reason) {
      if (sequence === deviceRequest.current) onError(errorMessage(reason, t`Could not inspect Tape`));
    } finally {
      if (sequence === deviceRequest.current) setChecking(false);
    }
  };

  /** Reads devices and their saved defaults when the dialog opens. */
  const load = async () => {
    const sequence = ++request.current;
    setDefaultsError("");
    const [, settings] = await Promise.allSettled([tapeDevices.load(), getSettingsGroup(SettingsGroup.DEVICE)]);
    if (sequence !== request.current) return;
    if (settings.status === "fulfilled") setDefaults(settings.value);
    else setDefaultsError(errorMessage(settings.reason, devicesFailure));
  };
  const reset = () => {
    request.current++;
    deviceRequest.current++;
    tapeDevices.reset();
    resetInspection();
    setDefaults(null);
    setDefaultsError("");
    setRefreshing(false);
    setDeviceReport(null);
    setRegistered(undefined);
    setForm(emptyTapeForm());
    formatEdited.current = false;
    editedOptions.current = {};
    editedCompression.current = {};
    setConfirmation("");
    setChecking(false);
    setCheckedBarcode("");
    setCheckedMode(ArchiveWriteMode.UNSPECIFIED);
    setCheckedOptions(undefined);
  };
  const selectDevice = (device: string) => {
    if (!defaults) {
      onError(t`Device defaults are unavailable. Refresh devices to try again.`);
      return;
    }
    deviceRequest.current++;
    resetInspection();
    setRegistered(undefined);
    setCheckedBarcode("");
    setChecking(false);
    setDeviceReport(null);
    setConfirmation("");
    const config = defaults?.devices.find((value) => value.device === device)?.options;
    const saved = config?.oneofKind === "tape" ? config.tape : undefined;
    const format = formatEdited.current ? form.format : (saved?.defaultFormat ?? defaultTapeFormat);
    // The device's saved value, else the built-in one, fills each field; the operator's edits stay.
    const options: TarFormat = {
      recordMode: editedOptions.current.recordMode ?? saved?.tarFormat?.recordMode ?? builtInTarFormat.recordMode,
      recordBytes: editedOptions.current.recordBytes ?? saved?.tarFormat?.recordBytes ?? builtInTarFormat.recordBytes,
    };
    // Likewise the device's saved Compression over the built-in values, under the operator's edits.
    const compression: CompressionOptions = { ...resolveCompression(saved?.compression, defaults.builtinCompression), ...editedCompression.current };
    setForm((current) => ({
      ...current,
      device,
      barcode: "",
      format,
      mode: format === "tar_pax_v1" ? ArchiveWriteMode.FORMAT : ArchiveWriteMode.UNSPECIFIED,
      options,
      compression,
    }));
    if (format === "ltfs_v1") void inspectTape(device);
    if (format === "tar_pax_v1") void inspectRaw(device);
  };
  /** Choosing Tape selects the only available drive unless one is already chosen. */
  const selectSoleDevice = () => {
    const available = soleAvailableDevice(devices ?? []);
    if (available && !form.device) selectDevice(available);
  };
  const refreshDevices = async () => {
    const sequence = request.current;
    setRefreshing(true);
    try {
      const [devices, settings] = await Promise.all([tapeDevices.refresh(), defaults ? Promise.resolve(defaults) : getSettingsGroup(SettingsGroup.DEVICE)]);
      if (!devices || sequence !== request.current) return;
      setDefaults(settings);
      setDefaultsError("");
      if (!devices.some((value) => value.device === form.device && !value.busy)) {
        deviceRequest.current++;
        setForm((value) => ({ ...value, device: "", barcode: "", mode: ArchiveWriteMode.UNSPECIFIED }));
        resetInspection();
        setRegistered(undefined);
        setDeviceReport(null);
      }
    } finally {
      if (sequence === request.current) setRefreshing(false);
    }
  };
  const changeFormat = (format: string) => {
    formatEdited.current = true;
    deviceRequest.current++;
    resetInspection();
    setDeviceReport(null);
    setForm((value) => ({
      ...value,
      format,
      mode: format === "tar_pax_v1" ? ArchiveWriteMode.FORMAT : ArchiveWriteMode.UNSPECIFIED,
    }));
    if (format === "ltfs_v1") void inspectTape(form.device, barcode || undefined);
    else void inspectRaw(form.device, barcode || undefined, ArchiveWriteMode.FORMAT);
  };
  const changeBarcode = (value: string) => {
    deviceRequest.current++;
    resetInspection();
    setRegistered(undefined);
    setCheckedBarcode("");
    setChecking(false);
    onError("");
    setConfirmation("");
    setForm((current) => ({ ...current, barcode: value, ...(tar ? {} : { mode: ArchiveWriteMode.UNSPECIFIED }) }));
  };
  const check = () => (tar ? void inspectRaw(form.device, barcode, form.mode) : void inspectTape(form.device, barcode));
  /** A checked or pending tar barcode is checked again, because the server answers one action. */
  const changeMode = (mode: ArchiveWriteMode) => {
    setForm((value) => ({ ...value, mode }));
    if (tar && barcode && (checkedBarcode === barcode || (checking && checkingBarcode.current === barcode))) void inspectRaw(form.device, barcode, mode);
  };
  /** Each write chooses its own Compression; the edit stays when another device is selected. */
  const changeCompression = (compression: CompressionOptions) => {
    editedCompression.current = { ...editedCompression.current, ...changedCompressionFields(form.compression, compression) };
    setForm((value) => ({ ...value, compression }));
  };
  const changeName = (name: string) => setForm((value) => ({ ...value, name }));
  /** A checked FORMAT barcode is checked again with valid edited options, because the answer covers the options it was given. */
  const changeOptions = (options: TarFormat) => {
    const changed = { ...editedOptions.current };
    for (const key of ["recordMode", "recordBytes"] as const) {
      if (options[key] !== form.options[key]) Object.assign(changed, { [key]: options[key] });
    }
    editedOptions.current = changed;
    setForm((value) => ({ ...value, options }));
    const checked = checkedBarcode === barcode || (checking && checkingBarcode.current === barcode);
    if (tar && formatMode && barcode && checked && !validateConcreteTarFormat(options)) void inspectRaw(form.device, barcode, form.mode, options);
  };

  // The opening read publishes devices together with the defaults and Volumes it waits for.
  const devices = opening ? null : tapeDevices.devices;
  const devicesLoading = opening || refreshing || tapeDevices.loading;
  const devicesError = [tapeDevices.error, defaultsError].filter(Boolean).join(" · ");
  const existing = registered ?? inspected?.media;
  const barcode = form.barcode.trim().toUpperCase();
  // The name a FORMAT gives a new Tape when its own Name field is empty: readinfo's suggested name,
  // else the barcode. Only the LTFS inspection above, not the tar write check, carries a suggestion.
  const defaultName = inspected?.defaultName || barcode;
  const tar = form.format === "tar_pax_v1";
  const formatMode = form.mode === ArchiveWriteMode.FORMAT;
  // The server's answer covers the checked barcode, action and, for FORMAT, record options only.
  const sameOptions = checkedOptions?.recordMode === form.options.recordMode && checkedOptions?.recordBytes === form.options.recordBytes;
  const verdict = deviceReport && checkedBarcode === barcode && checkedMode === form.mode && (!formatMode || sameOptions) ? deviceReport : null;
  const effectiveOptions = form.options;
  const optionError = validateConcreteTarFormat(effectiveOptions);
  const compressionIssue = concreteCompressionError(form.compression);
  const writeDetail = verdict && !verdict.writable ? verdict.writeDetail : "";
  // The inspection and the server's write answer are shown as information; the attempt checks the medium.
  const canSubmit =
    !devicesLoading &&
    devices?.some((value) => value.device === form.device && !value.busy) &&
    isTapeBarcode(barcode) &&
    (tar ? !formatMode || !optionError : form.format === "ltfs_v1") &&
    form.mode !== ArchiveWriteMode.UNSPECIFIED &&
    !compressionIssue &&
    (!formatOnly || (formatMode && !existing)) &&
    (!formatMode || confirmation === barcode);
  // FORMAT states the format; APPEND takes the stored one.
  const target = (): ArchiveMediaTarget =>
    ArchiveMediaTarget.create({
      kind: MediaKind.TAPE,
      device: form.device,
      mode: form.mode,
      identity: barcode,
      name: form.name.trim(),
      profile: formatMode ? tapeProfileFor(form.format, tar ? form.options : undefined) : undefined,
      compression: form.compression,
    });

  return {
    form,
    defaults,
    devices,
    devicesLoading,
    devicesError,
    inspection,
    deviceReport,
    existing,
    barcode,
    defaultName,
    tar,
    formatMode,
    formatOnly,
    checking,
    confirmation,
    effectiveOptions,
    optionError,
    writeDetail,
    canSubmit: !!canSubmit,
    target,
    load,
    reset,
    selectDevice,
    selectSoleDevice,
    refreshDevices,
    changeFormat,
    changeBarcode,
    check,
    changeMode,
    changeName,
    changeOptions,
    changeCompression,
    setConfirmation,
  };
};
