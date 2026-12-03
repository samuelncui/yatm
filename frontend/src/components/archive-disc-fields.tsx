import { t } from "@lingui/core/macro";
import { useState } from "react";

import Checkbox from "@mui/material/Checkbox";
import TextField from "@mui/material/TextField";

import { ArchiveWriteMode, MediaKind, ArchiveMediaTarget, type CompressionOptions, type DeviceSettings } from "@/entity";
import { ArchiveCompressionSection, changedCompressionFields, concreteCompressionError, resolveCompression } from "@/components/compression-options";
import { Feedback } from "@/components/feedback";
import { SettingsField } from "@/components/settings-field";
import { TapeDeviceChoice, soleAvailableDevice } from "@/components/tape-device-choice";
import { useTapeDevices } from "@/components/use-tape-devices";

/** The read-back a Disc device's saved settings choose: on unless they turn it off. */
export const deviceReadBack = (settings: DeviceSettings, device: string) => {
  const options = settings.devices.find((value) => value.device === device)?.options;
  return options?.oneofKind === "disc" ? (options.disc.readBack ?? true) : true;
};

/**
 * The Disc choice of an Archive's Media step: a Disc device, the new Disc's name, its read-back and
 * its Compression. Choosing a device copies its read-back setting into the checkbox, and the burn
 * carries the checkbox's value. Compression starts off with the built-in values, as a Volume's does,
 * and the user's edits stay on top. The user's changes apply to this burn only and survive the
 * Device settings arriving late; while those are unknown, the burn waits.
 */
export function useArchiveDisc({
  settings,
  opening,
  refreshSettings,
}: {
  settings: DeviceSettings | null;
  opening: boolean;
  refreshSettings: () => Promise<void>;
}) {
  const devices = useTapeDevices(undefined, "disc");
  const [device, setDevice] = useState("");
  const [name, setName] = useState("");
  // A change applies to this burn only.
  const [readBack, setReadBack] = useState<boolean>();
  const [compressionEdits, setCompressionEdits] = useState<CompressionOptions>({});
  const load = async () => {
    const listed = await devices.load();
    if (listed) setDevice((current) => current || soleAvailableDevice(listed));
  };
  const reset = () => {
    devices.reset();
    setDevice("");
    setName("");
    setReadBack(undefined);
    setCompressionEdits({});
  };
  const compression: CompressionOptions = { ...resolveCompression({ enabled: false }, settings?.builtinCompression), ...compressionEdits };
  const setCompression = (value: CompressionOptions) => setCompressionEdits((current) => ({ ...current, ...changedCompressionFields(compression, value) }));
  const checked = readBack ?? (settings && device ? deviceReadBack(settings, device) : undefined);
  const target = (): ArchiveMediaTarget =>
    ArchiveMediaTarget.create({ kind: MediaKind.DISC, device, mode: ArchiveWriteMode.FORMAT, name: name.trim(), compression, readBack: checked });
  const canSubmit = !!device && checked !== undefined && !!settings && !concreteCompressionError(compression);
  const settingsMissing = !opening && !!device && !settings;
  return {
    devices,
    device,
    setDevice,
    name,
    setName,
    checked,
    setReadBack,
    compression,
    setCompression,
    load,
    reset,
    target,
    canSubmit,
    settingsMissing,
    refreshSettings,
  };
}

export type ArchiveDisc = ReturnType<typeof useArchiveDisc>;

export const ArchiveDiscFields = ({ disc, submitting }: { disc: ArchiveDisc; submitting: boolean }) => (
  <>
    <TapeDeviceChoice
      disc
      devices={disc.devices.devices}
      loading={disc.devices.loading}
      value={disc.device}
      disabled={submitting}
      onChange={(device) => {
        disc.setDevice(device);
        disc.setReadBack(undefined);
      }}
      onRefresh={async () => {
        await disc.devices.refresh();
        if (disc.settingsMissing) await disc.refreshSettings();
      }}
    />
    <TextField
      margin="normal"
      fullWidth
      label={t`Disc name`}
      placeholder={t`The Disc's filesystem UUID`}
      value={disc.name}
      disabled={submitting}
      helperText={t`Empty names the Disc after its identity, the filesystem UUID the burn writes. The name is the volume label: at most 32 bytes, no control characters. The disc in the drive must be blank; it is closed after burning.`}
      onChange={(event) => disc.setName(event.target.value)}
    />
    {disc.settingsMissing && <Feedback severity="error">{t`Device defaults are unavailable. Refresh devices to try again.`}</Feedback>}
    <SettingsField
      label={t`Read back after burning`}
      description={t`Reads every burned file back and keeps only matching files. This choice applies to this burn only.`}
      control={
        <Checkbox
          checked={disc.checked ?? false}
          indeterminate={disc.checked === undefined}
          disabled={submitting || !disc.device}
          onChange={(_, value) => disc.setReadBack(value)}
        />
      }
    />
    {disc.device && <ArchiveCompressionSection value={disc.compression} disabled={submitting} onChange={disc.setCompression} />}
  </>
);
