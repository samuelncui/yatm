import { t } from "@lingui/core/macro";
import { useCallback, useEffect, useRef, useState } from "react";
import { useSearchParams } from "react-router";
import { isWritableTapeFormat, ltfsUnsupported, ltfsUnsupportedReason } from "@/components/tape-format";
import { Alert, Button, Checkbox, LinearProgress, MenuItem, Stack, TextField } from "@mui/material";
import { mediaCli } from "@/api";
import {
  DeviceConfig,
  DeviceKind,
  DeviceSettings,
  DiscDeviceSettings,
  SettingsGroup,
  TapeDeviceSettings,
  TapeReadOrder,
  TapeReadParameters,
  TapeRecordMode,
  TarFormat,
  type InspectDeviceResponse,
  defaultCapacityPollSeconds,
  defaultReadPlanningSeconds,
  defaultTapeFormat,
  defaultTarRecordBytes,
  defaultTarRecordMode,
  minCapacityPollSeconds,
} from "@/entity";
import { changeCommittedSettings, loadCommittedSettings, useSettingsEditor } from "@/components/settings-editor";
import { useAppStore } from "@/state/react";
import { SettingsActions, SettingsEditorFeedback, SettingsSection } from "@/components/settings-page";
import { SettingsField } from "@/components/settings-field";
import { deviceReadBack } from "@/components/archive-disc-fields";
import { DeviceInspectionResult } from "@/components/tape-device-choice";
import { TarFormatFields, validateTarFormat } from "@/components/tar-format";
import { useTapeDevices } from "@/components/use-tape-devices";
import { Feedback } from "@/components/feedback";
import { ActionRow } from "@/components/action-row";
import { errorMessage, withRemark } from "@/tools";
import { CalibrationButton } from "./settings-device-calibration";
import { compressionError, compressionSummary, resolveCompression } from "@/components/compression-options";
import { DeviceCompressionFields } from "./settings-device-compression";
import { ReadParametersTable, withReadParameters } from "./settings-device-read-parameters";

/** The settings with one device's entry replaced, or added when it has none. */
const withDevice = (settings: DeviceSettings, value: DeviceConfig): DeviceSettings => ({
  ...settings,
  devices: settings.devices.some((entry) => entry.device === value.device)
    ? settings.devices.map((entry) => (entry.device === value.device ? value : entry))
    : [...settings.devices, value],
});

const savedEntry = (settings: DeviceSettings | undefined, device: string) => settings?.devices.find((entry) => entry.device === device);
const tapeSettings = (config?: DeviceConfig) => (config?.options.oneofKind === "tape" ? config.options.tape : TapeDeviceSettings.create());

export const DeviceSettingsBrowser = () => {
  const editor = useSettingsEditor(SettingsGroup.DEVICE, DeviceSettings);
  const store = useAppStore();
  // A Calibration may have stored read parameters since the settings were read, so an earlier read is repeated.
  useEffect(() => {
    if (store.getState().settings[SettingsGroup.DEVICE]?.value) void loadCommittedSettings(store, SettingsGroup.DEVICE, true).catch(() => {});
  }, [store]);
  const { devices, loading: listing, error: listError, load: loadDevices } = useTapeDevices(t`Could not list devices`, "all");
  const [params] = useSearchParams();
  // A link from a Job may name the device to show.
  const [selected, setSelected] = useState(() => params.get("device") ?? "");
  const [deviceError, setDeviceError] = useState("");
  const [reply, setReply] = useState<InspectDeviceResponse | null>(null);
  const [inspecting, setInspecting] = useState(false);
  const sequence = useRef(0);
  useEffect(() => {
    void loadDevices();
    const current = sequence;
    return () => {
      current.current++;
    };
  }, [loadDevices]);
  const names = [...new Set([...(devices ?? []).map((value) => value.device), ...(editor.draft?.devices ?? []).map((value) => value.device)])];
  // A selection that is neither listed nor saved falls back to the first remaining entry.
  const device = names.includes(selected) ? selected : names[0] || "";
  const summary = devices?.find((value) => value.device === device);
  // A reply describes one device, and the shown one can change while it is under way.
  const report = reply?.device?.device === device ? reply : null;
  const config = editor.draft?.devices.find((value) => value.device === device);
  // A Disc device has only its read-back setting; an inactive saved entry keeps the kind it was saved with.
  const disc = summary ? summary.kind === DeviceKind.DISC : config?.options.oneofKind === "disc";
  const discSettings = config?.options.oneofKind === "disc" ? config.options.disc : DiscDeviceSettings.create();
  const readBack = editor.draft ? deviceReadBack(editor.draft, device) : true;
  const busyDetail = summary?.detail || t`Device in use`;
  const tape = tapeSettings(config);
  const options = tape.tarFormat ?? TarFormat.create();
  const format = tape.defaultFormat ?? defaultTapeFormat;
  // A drive known to lack an LTO-5 or later density offers only Tar; a saved LTFS default stays visible as unsupported.
  const noLtfs = ltfsUnsupported(report);
  const recordBytes = String(options.recordBytes);
  const pollSeconds = String(tape.capacityPollIntervalSeconds);
  const defaultKib = String(defaultTarRecordBytes / 1024);
  const defaultPollSeconds = String(defaultCapacityPollSeconds);
  const minPollSeconds = String(minCapacityPollSeconds);
  const defaultPlanningSeconds = String(defaultReadPlanningSeconds);
  const planningSeconds = String(tape.readPlanningSeconds);
  const records = options.recordBytes === undefined ? t`${defaultKib} KiB (default)` : t`${recordBytes} bytes`;
  const polling =
    tape.capacityPollIntervalSeconds === undefined
      ? t`Auto (${defaultPollSeconds} seconds)`
      : tape.capacityPollIntervalSeconds === 0
        ? t`Off`
        : t`${pollSeconds} seconds`;
  const mode =
    (options.recordMode ?? defaultTarRecordMode) === TapeRecordMode.FIXED
      ? t({ message: "fixed", context: "Tar record mode" })
      : t({ message: "variable", context: "Tar record mode" });
  const planning = tape.readPlanningSeconds === undefined ? t`${defaultPlanningSeconds} seconds (default)` : t`${planningSeconds} seconds`;
  const advancedSummary = t`Tar records ${mode}, ${records}; capacity polling ${polling}; read planning ${planning}`;
  const change = (next: TapeDeviceSettings) => replace(DeviceConfig.create({ device, options: { oneofKind: "tape", tape: next } }));
  const changeDisc = (next: DiscDeviceSettings) => replace(DeviceConfig.create({ device, options: { oneofKind: "disc", disc: next } }));
  const replace = (value: DeviceConfig) => {
    if (editor.draft && device) editor.setDraft(withDevice(editor.draft, value));
  };
  // The dialog of one generation saves by itself, so it changes only that generation of the saved settings.
  const saveParameters = async (next: TapeReadParameters) => {
    await changeCommittedSettings(store, SettingsGroup.DEVICE, (settings) => {
      const saved = tapeSettings(savedEntry(settings, device));
      const readParameters = withReadParameters(saved.readParameters, settings.builtinReadParameters, next);
      return withDevice(settings, DeviceConfig.create({ device, options: { oneofKind: "tape", tape: { ...saved, readParameters } } }));
    });
  };
  const selectDevice = (name: string) => {
    sequence.current++;
    setSelected(name);
    setInspecting(false);
    setDeviceError("");
  };
  const inspect = useCallback(async (device: string) => {
    const current = ++sequence.current;
    setInspecting(true);
    setDeviceError("");
    try {
      const reply = await mediaCli.inspectDevice({ device }).response;
      if (current === sequence.current) setReply(reply);
    } catch (reason) {
      if (current === sequence.current) setDeviceError(errorMessage(reason, t`Could not inspect device`));
    } finally {
      if (current === sequence.current) setInspecting(false);
    }
  }, []);
  // The drive itself says which LTO generations it reads. The query moves no tape, and a drive in use is not asked.
  const inspected = summary?.kind === DeviceKind.TAPE ? device : "";
  useEffect(() => {
    if (inspected) void inspect(inspected);
  }, [inspect, inspected, devices]);
  const save = async () => {
    if (!editor.draft) return;
    const keys = new Set<string>();
    for (const entry of editor.draft.devices) {
      let error = "";
      if (!entry.device.trim() || keys.has(entry.device)) error = t`Device entries must have nonempty, unique names.`;
      keys.add(entry.device);
      if (error) {
        if (entry.device !== device) selectDevice(entry.device);
        editor.reject(error);
        return;
      }
      if (entry.options.oneofKind === "tape") {
        error =
          readOrderError(entry.options.tape.readOrder) ||
          validateTarFormat(entry.options.tape.tarFormat ?? TarFormat.create()) ||
          capacityPollError(entry.options.tape.capacityPollIntervalSeconds) ||
          readPlanningError(entry.options.tape.readPlanningSeconds) ||
          compressionError(entry.options.tape.compression);
      }
      if (!error) continue;
      if (entry.device !== device) selectDevice(entry.device);
      editor.reject("");
      return;
    }
    // The page does not edit read parameters, so it keeps those that a dialog or a Calibration stored meanwhile.
    await editor.save((latest, next) => ({
      ...next,
      devices: [
        ...next.devices.map((entry): DeviceConfig => {
          if (entry.options.oneofKind !== "tape") return entry;
          const { readParameters } = tapeSettings(savedEntry(latest, entry.device));
          return { ...entry, options: { oneofKind: "tape", tape: { ...entry.options.tape, readParameters } } };
        }),
        ...latest.devices.filter((entry) => !savedEntry(next, entry.device)),
      ],
    }));
  };
  const disabled = editor.loading || editor.saving;
  return (
    <>
      <SettingsEditorFeedback
        loading={editor.loading}
        saving={editor.saving}
        error={editor.error}
        invalid={editor.invalid}
        saved={editor.saved}
        dirty={editor.dirty}
        hasDraft={!!editor.draft}
        onReload={editor.reload}
      />
      {/* Listing devices is not loading saved settings, so it neither relabels nor blocks their reload. */}
      {listing && !editor.loading && <LinearProgress aria-label={t`Loading devices`} />}
      {listError && <Feedback severity="error">{listError}</Feedback>}
      <Stack
        component="form"
        noValidate
        spacing={2}
        onSubmit={(event) => {
          event.preventDefault();
          void save();
        }}
      >
        {editor.draft && (
          <>
            {/* The chosen device scopes every section below, so its chooser and list refresh stand above them. */}
            {names.length > 0 && (
              <TextField
                select
                fullWidth
                label={t`Device`}
                value={device}
                disabled={disabled}
                helperText={summary && (summary.busy ? t`Busy: ${busyDetail}` : summary.detail || t`Available`)}
                slotProps={{ formHelperText: { role: "status" } }}
                onChange={(event) => selectDevice(event.target.value)}
              >
                {names.map((name) => (
                  <MenuItem key={name} value={name}>
                    {withRemark(name, !devices?.some((value) => value.device === name) && t`Inactive`)}
                  </MenuItem>
                ))}
              </TextField>
            )}
            {names.length > 0 && !summary && devices !== null && (
              <Alert severity="info">{t`This saved entry is inactive. Its Device settings do not authorize device access.`}</Alert>
            )}
          </>
        )}
        {/* The device list loads apart from the saved settings, so its retry does not wait for them. */}
        <ActionRow>
          <Button type="button" disabled={listing || editor.saving} onClick={() => void loadDevices()}>
            {t`Refresh devices`}
          </Button>
        </ActionRow>
        {editor.draft && (
          <>
            <SettingsSection
              title={t`Device defaults`}
              description={
                <>
                  {!disc && <>{t`Write defaults apply to new FORMAT; APPEND and reads keep the Tape's storage profile.`} </>}
                  <a href="https://github.com/samuelncui/yatm/blob/v1/docs/operations/devices.md">{t`Device guide`}</a>
                </>
              }
            >
              {names.length === 0 ? (
                devices !== null && <Alert severity="info">{t`No device is configured.`}</Alert>
              ) : (
                <>
                  {disc && (
                    <SettingsField
                      label={t`Read back after burning`}
                      description={t`Reads every burned file back and keeps only matching files before the Disc is created. A burn can change this for itself.`}
                      control={<Checkbox checked={readBack} disabled={disabled} onChange={(_, readBack) => changeDisc({ ...discSettings, readBack })} />}
                    />
                  )}
                  {!disc && (
                    <>
                      <TextField
                        select
                        fullWidth
                        label={t`Default Tape format`}
                        // An unset format means Tar, so it shows as Tar rather than as a separate entry.
                        value={format}
                        disabled={disabled}
                        helperText={noLtfs ? ltfsUnsupportedReason() : undefined}
                        onChange={(event) => change({ ...tape, defaultFormat: event.target.value })}
                      >
                        {(!noLtfs || format === "ltfs_v1") && <MenuItem value="ltfs_v1">{noLtfs ? t`LTFS (unsupported)` : "LTFS"}</MenuItem>}
                        <MenuItem value="tar_pax_v1">{t`Tar`}</MenuItem>
                        {!isWritableTapeFormat(format) && <MenuItem value={format}>{unsupportedLabel(format)}</MenuItem>}
                      </TextField>
                      {(!isWritableTapeFormat(format) || (noLtfs && format === "ltfs_v1")) && (
                        <Alert severity="warning">{noLtfs ? t`Choose Tar before using this default.` : t`Choose LTFS or Tar before using this default.`}</Alert>
                      )}
                      {format === "ltfs_v1" && <Alert severity="info">{t`Tar settings are inactive for LTFS.`}</Alert>}
                      <TextField
                        select
                        fullWidth
                        label={t`Read order`}
                        value={tape.readOrder === TapeReadOrder.UNSPECIFIED ? TapeReadOrder.LOGICAL : tape.readOrder}
                        disabled={disabled}
                        error={!!readOrderError(tape.readOrder)}
                        helperText={
                          readOrderError(tape.readOrder) || t`Auto plans the selection when positions and costs apply; otherwise it reads in logical order.`
                        }
                        onChange={(event) => change({ ...tape, readOrder: Number(event.target.value) })}
                      >
                        <MenuItem value={TapeReadOrder.LOGICAL}>{t`Logical`}</MenuItem>
                        <MenuItem value={TapeReadOrder.AUTO}>{t`Auto`}</MenuItem>
                        {readOrderError(tape.readOrder) && <MenuItem value={tape.readOrder}>{unsupportedLabel(String(tape.readOrder))}</MenuItem>}
                      </TextField>
                    </>
                  )}
                </>
              )}
            </SettingsSection>
            {device && !disc && (
              <SettingsSection
                title={t`Advanced`}
                collapsible
                hasError={!!(validateTarFormat(options) || capacityPollError(tape.capacityPollIntervalSeconds) || readPlanningError(tape.readPlanningSeconds))}
                description={advancedSummary}
              >
                <TarFormatFields value={options} disabled={disabled} onChange={(tarFormat) => change({ ...tape, tarFormat })} />
                <TextField
                  fullWidth
                  type="number"
                  label={t`Tar capacity polling interval (seconds)`}
                  placeholder={t`Auto (${defaultPollSeconds} seconds)`}
                  value={tape.capacityPollIntervalSeconds ?? ""}
                  disabled={disabled}
                  slotProps={{ htmlInput: { min: 0, max: 0xffffffff, step: 1 }, inputLabel: { shrink: true } }}
                  error={!!capacityPollError(tape.capacityPollIntervalSeconds)}
                  helperText={
                    capacityPollError(tape.capacityPollIntervalSeconds) || t`Empty for Auto, 0 for Off, otherwise at least ${minPollSeconds} seconds.`
                  }
                  onChange={(event) => change({ ...tape, capacityPollIntervalSeconds: event.target.value === "" ? undefined : Number(event.target.value) })}
                />
                <TextField
                  fullWidth
                  type="number"
                  label={t`Read planning budget (seconds)`}
                  placeholder={t`${defaultPlanningSeconds} seconds (default)`}
                  value={tape.readPlanningSeconds ?? ""}
                  disabled={disabled}
                  slotProps={{ htmlInput: { min: 1, max: 0xffffffff, step: 1 }, inputLabel: { shrink: true } }}
                  error={!!readPlanningError(tape.readPlanningSeconds)}
                  helperText={
                    readPlanningError(tape.readPlanningSeconds) ||
                    (tape.readOrder === TapeReadOrder.AUTO ? t`Limit for planning one Tape's read order.` : t`Used only when Read order is Auto.`)
                  }
                  onChange={(event) => change({ ...tape, readPlanningSeconds: event.target.value === "" ? undefined : Number(event.target.value) })}
                />
              </SettingsSection>
            )}
            {device && !disc && (
              <SettingsSection
                title={t`Compression`}
                description={compressionSummary(resolveCompression(tape.compression, editor.draft.builtinCompression))}
                collapsible
                hasError={!!compressionError(tape.compression)}
              >
                <DeviceCompressionFields
                  value={tape.compression}
                  builtin={editor.draft.builtinCompression}
                  disabled={disabled}
                  onChange={(compression) => change({ ...tape, compression })}
                />
              </SettingsSection>
            )}
            {device && !disc && (
              <>
                <SettingsSection
                  title={t`Read parameters`}
                  description={tape.readOrder === TapeReadOrder.AUTO ? undefined : t`With Logical read order, only reads of tar Tapes use them.`}
                  collapsible
                >
                  <ReadParametersTable
                    key={device}
                    value={tapeSettings(savedEntry(editor.settings, device)).readParameters}
                    builtin={editor.draft.builtinReadParameters}
                    report={report}
                    disabled={disabled}
                    onSave={saveParameters}
                  />
                  <ActionRow>
                    <CalibrationButton device={device} disabled={disabled || !summary} />
                  </ActionRow>
                </SettingsSection>
                <SettingsSection
                  title={t`Device details`}
                  description={t`What the device reports, and the last prepared read when there is one. These do not establish the current Tape's effective model.`}
                  collapsible
                  hasError={!!deviceError}
                >
                  {deviceError && <Feedback severity="error">{deviceError}</Feedback>}
                  <ActionRow>
                    <Button type="button" disabled={disabled || inspecting || !summary} onClick={() => void inspect(device)}>
                      {inspecting ? t`Inspecting device…` : t`Refresh device details`}
                    </Button>
                  </ActionRow>
                  {report && <DeviceInspectionResult reply={report} />}
                </SettingsSection>
              </>
            )}
          </>
        )}
        <SettingsActions dirty={editor.dirty} loading={editor.loading} saving={editor.saving} onCancel={editor.cancel} />
      </Stack>
    </>
  );
};

const unsupportedLabel = (value: string) => t`${value} (unsupported)`;

const readOrderError = (order: TapeReadOrder): string =>
  order === TapeReadOrder.UNSPECIFIED || order === TapeReadOrder.LOGICAL || order === TapeReadOrder.AUTO ? "" : t`Choose Logical or Auto read order.`;

const capacityPollError = (seconds?: number): string => {
  if (seconds === undefined || seconds === 0 || (Number.isInteger(seconds) && seconds >= minCapacityPollSeconds && seconds <= 0xffffffff)) return "";
  const min = String(minCapacityPollSeconds);
  return t`Capacity polling interval must be 0 (Off) or a whole number between ${min} and 4294967295 seconds.`;
};

const readPlanningError = (seconds?: number): string =>
  seconds !== undefined && (!Number.isInteger(seconds) || seconds < 1 || seconds > 0xffffffff)
    ? t`Read planning budget must be a whole number between 1 and 4294967295 seconds.`
    : "";
