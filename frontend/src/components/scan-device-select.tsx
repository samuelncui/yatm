import { t } from "@lingui/core/macro";
import { useEffect } from "react";
import { ListSubheader, MenuItem, TextField } from "@mui/material";
import { DeviceKind, MediaKind, ReadMediaTarget, type ScanJobSpec } from "@/entity";
import { ScriptGroupSelect, type ScriptGroupChoice } from "./script-group-select";
import { deviceLabel, diskUsable } from "./tape-device-choice";
import type { TapeDevices } from "./use-tape-devices";

/** The device a Media Scan reads: a configured Tape or Disc drive, or a Hard disk. */
export type ScanDevice = { kind: "tape" | "disc" | "volume"; device: string };

export const deviceKey = (device: ScanDevice) => `${device.kind}:${device.device}`;

export function parseDeviceKey(key: string): ScanDevice | null {
  const at = key.indexOf(":");
  const kind = key.slice(0, at);
  const name = key.slice(at + 1);
  if (at < 0 || !name) return null;
  if (kind === "tape" || kind === "disc" || kind === "volume") return { kind, device: name };
  return null;
}

const mediaKinds = { tape: MediaKind.TAPE, disc: MediaKind.DISC, volume: MediaKind.VOLUME } as const;

/** The device a Scan specification names, if it names one. */
export function specDevice(spec: ScanJobSpec): ScanDevice | null {
  const target = spec.target;
  if (!target?.device) return null;
  switch (target.kind) {
    case MediaKind.TAPE:
      return { kind: "tape", device: target.device };
    case MediaKind.DISC:
      return { kind: "disc", device: target.device };
    case MediaKind.VOLUME:
      return { kind: "volume", device: target.device };
    default:
      return null;
  }
}

/** The specification's target for one device; a Volume names its Script group. */
export function deviceTarget(device: ScanDevice, scriptGroup = ""): ReadMediaTarget {
  return ReadMediaTarget.create({ kind: mediaKinds[device.kind], device: device.device, scriptGroup: device.kind === "volume" ? scriptGroup : "" });
}

/**
 * Chooses the device a Media Scan reads. `hint` names the kind a caller expects, such as the kind of a
 * Media the user started from; while nothing is chosen, the sole drive of that kind is chosen for them.
 * A Hard disk also takes a Script group, whose resolved value the caller owns and submits. `list` is
 * the caller's `useTapeDevices(…, "media")`, loaded here.
 */
export const ScanDeviceSelect = ({
  value,
  hint,
  list,
  scriptGroup,
  disabled,
  onChange,
}: {
  value: ScanDevice | null;
  hint?: ScanDevice["kind"];
  list: TapeDevices;
  scriptGroup: ScriptGroupChoice;
  disabled?: boolean;
  onChange: (device: ScanDevice) => void;
}) => {
  const { devices, scriptGroups, error, load } = list;
  useEffect(() => {
    void load();
  }, [load]);

  const tapes = (devices ?? []).filter((drive) => drive.kind === DeviceKind.TAPE);
  const discs = (devices ?? []).filter((drive) => drive.kind === DeviceKind.DISC);
  const disks = (devices ?? []).filter((drive) => drive.kind === DeviceKind.VOLUME);
  useEffect(() => {
    if (value || !devices || !hint || hint === "volume") return;
    const choices = devices.filter((drive) => drive.kind === (hint === "tape" ? DeviceKind.TAPE : DeviceKind.DISC));
    if (choices.length === 1) onChange({ kind: hint, device: choices[0].device });
  }, [value, hint, devices, onChange]);

  const options = [
    ...(tapes.length ? [<ListSubheader key="tape">{t`Tape drives`}</ListSubheader>] : []),
    ...tapes.map((drive) => (
      <MenuItem key={`tape:${drive.device}`} value={`tape:${drive.device}`}>
        {drive.busy ? t`${drive.device} (busy)` : drive.device}
      </MenuItem>
    )),
    ...(discs.length ? [<ListSubheader key="disc">{t`Disc drives`}</ListSubheader>] : []),
    ...discs.map((drive) => (
      <MenuItem key={`disc:${drive.device}`} value={`disc:${drive.device}`}>
        {drive.busy ? t`${drive.device} (busy)` : drive.device}
      </MenuItem>
    )),
    ...(disks.length ? [<ListSubheader key="volume">{t`Hard disks`}</ListSubheader>] : []),
    ...disks.map((disk) => (
      <MenuItem
        key={`volume:${disk.device}`}
        value={`volume:${disk.device}`}
        disabled={!diskUsable(disk)}
        sx={{ whiteSpace: "normal", overflowWrap: "anywhere" }}
      >
        {deviceLabel(disk, true)}
      </MenuItem>
    )),
  ];
  const key = value ? deviceKey(value) : "";
  // A chosen device the lists do not show stays selectable, as a recreated Scan's may be.
  const listed = !value || options.some((option) => option.key === key);
  return (
    <>
      <TextField
        select
        required
        label={t`Device`}
        value={key}
        disabled={disabled}
        error={!!error}
        helperText={
          error ||
          (devices && options.length === 0 ? t`No drive or Hard disk is available.` : t`The Scan reads whatever medium the device holds when it starts.`)
        }
        onChange={(event) => {
          const device = parseDeviceKey(event.target.value);
          if (device) onChange(device);
        }}
      >
        {options}
        {!listed && value && <MenuItem value={key}>{value.device}</MenuItem>}
      </TextField>
      {value?.kind === "volume" && (
        <ScriptGroupSelect groups={scriptGroups} value={scriptGroup.value} disabled={disabled} margin="none" onChange={scriptGroup.choose} />
      )}
    </>
  );
};
