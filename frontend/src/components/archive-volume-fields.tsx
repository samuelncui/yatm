import { t } from "@lingui/core/macro";
import { useState, type ReactNode } from "react";

import Alert from "@mui/material/Alert";
import DialogContentText from "@mui/material/DialogContentText";
import MenuItem from "@mui/material/MenuItem";
import Table from "@mui/material/Table";
import TableBody from "@mui/material/TableBody";
import TableCell from "@mui/material/TableCell";
import TableHead from "@mui/material/TableHead";
import TableRow from "@mui/material/TableRow";
import TextField from "@mui/material/TextField";

import { ArchiveMediaTarget, ArchiveWriteMode, MediaKind, type CompressionOptions, type DeviceSettings, type DiskSignature } from "@/entity";
import { ArchiveCompressionSection, changedCompressionFields, concreteCompressionError, resolveCompression } from "@/components/compression-options";
import { Feedback } from "@/components/feedback";
import { HardDiskInspection, useHardDiskChoice } from "@/components/hard-disk-choice";
import { ScriptGroupSelect } from "@/components/script-group-select";
import { TapeDeviceChoice } from "@/components/tape-device-choice";
import { closingMediaRegistered } from "@/components/media-series";
import { useTapeDevices } from "@/components/use-tape-devices";

/**
 * The Volume choice of an Archive's Media step: a Hard disk, which is inspected when chosen, the
 * Script group that mounts it, the name of the Volume's new Library record (asked only for a disk
 * without one, and cleared when another disk is chosen) and its Compression. A disk with a filesystem
 * is appended to by default; a disk without one can only be formatted, and an unregistered one may
 * be formatted too, after its device name is typed again. A registered disk offers no FORMAT, and
 * `formatOnly` (a Job that closes a Media series) offers nothing else.
 * Compression starts off with the built-in values and the user's edits stay on top; while the Device
 * settings are unknown the write waits.
 */
export function useArchiveVolume({ settings, opening, formatOnly }: { settings: DeviceSettings | null; opening: boolean; formatOnly: boolean }) {
  const disks = useTapeDevices(undefined, "volume");
  const [name, setName] = useState("");
  const [compressionEdits, setCompressionEdits] = useState<CompressionOptions>({});
  const [wantFormat, setWantFormat] = useState(false);
  const [confirmation, setConfirmation] = useState("");
  const choice = useHardDiskChoice(disks, () => {
    setName("");
    setWantFormat(false);
    setConfirmation("");
  });
  const { inspection, scriptGroup, device } = choice;
  const reset = () => {
    choice.reset();
    setName("");
    setWantFormat(false);
    setConfirmation("");
    setCompressionEdits({});
  };

  // What the inspection allows: APPEND needs a filesystem, FORMAT a disk that no Media record names.
  const inspected = !!inspection.reply && !inspection.loading;
  const hasFilesystem = inspected && !!inspection.reply?.identity;
  const registered = inspected && !!inspection.reply?.media;
  const formatAllowed = inspected && !registered;
  const format = formatAllowed && (formatOnly || !hasFilesystem || wantFormat);
  // The server formats only with a group that has a format script and lists the disk's type.
  const diskType = inspection.reply?.profile?.type ?? "";
  const formatGroups = disks.scriptGroups.filter((group) => group.canFormat && group.types.includes(diskType));
  const formatGroup = formatGroups.some((group) => group.name === scriptGroup.value)
    ? scriptGroup.value
    : formatGroups.length === 1
      ? formatGroups[0].name
      : "";
  const compression: CompressionOptions = { ...resolveCompression({ enabled: false }, settings?.builtinCompression), ...compressionEdits };
  const setCompression = (value: CompressionOptions) => setCompressionEdits((current) => ({ ...current, ...changedCompressionFields(compression, value) }));
  // A disk with a Library record keeps its name.
  const target = (): ArchiveMediaTarget =>
    ArchiveMediaTarget.create({
      kind: MediaKind.VOLUME,
      device,
      mode: format ? ArchiveWriteMode.FORMAT : ArchiveWriteMode.APPEND,
      name: inspection.reply?.media ? "" : name.trim(),
      compression,
      scriptGroup: format ? formatGroup : scriptGroup.value,
    });
  const ready = !!device && !!settings && !concreteCompressionError(compression);
  const canSubmit = ready && (format ? !!formatGroup && confirmation === device : !formatOnly && hasFilesystem && !!scriptGroup.value);
  const settingsMissing = !opening && !!device && !settings;
  return {
    disks,
    inspection,
    device,
    name,
    setName,
    compression,
    setCompression,
    scriptGroup,
    registered,
    existing: inspection.reply?.media,
    capacityBytes: disks.devices?.find((value) => value.device === device)?.capacityBytes,
    formatOnly,
    hasFilesystem,
    formatAllowed,
    format,
    setFormat: setWantFormat,
    formatGroups,
    formatGroup,
    confirmation,
    setConfirmation,
    select: choice.select,
    refresh: choice.refresh,
    retry: choice.retry,
    load: disks.load,
    reset,
    target,
    canSubmit,
    settingsMissing,
  };
}

export type ArchiveVolume = ReturnType<typeof useArchiveVolume>;

export const ArchiveVolumeFields = ({ volume, submitting, seriesFields }: { volume: ArchiveVolume; submitting: boolean; seriesFields: ReactNode }) => {
  const { inspection } = volume;
  const { registered, format } = volume;
  // Inspect falls back to the current identity for defaultName; FORMAT gives the record a new identity, so only a real suggestion is shown there.
  const identity = inspection.reply?.identity ?? "";
  const suggested = inspection.reply?.defaultName && inspection.reply.defaultName !== identity ? inspection.reply.defaultName : "";
  const namePlaceholder = suggested || (format ? t`The Volume's new identity` : identity || t`The Volume's identity`);
  return (
    <>
      <TapeDeviceChoice
        volume
        devices={volume.disks.devices}
        loading={volume.disks.loading}
        value={volume.device}
        disabled={submitting}
        onChange={volume.select}
        onRefresh={volume.refresh}
      />
      {volume.disks.error && <Feedback severity="error">{volume.disks.error}</Feedback>}
      {volume.device && (
        <>
          <HardDiskInspection choice={volume} disabled={submitting} />
          {volume.formatOnly && registered && <Feedback severity="error">{closingMediaRegistered()}</Feedback>}
          {volume.formatAllowed && !volume.hasFilesystem && <Alert severity="info">{t`This Hard disk has no filesystem, so it can only be formatted.`}</Alert>}
          {volume.formatAllowed && volume.hasFilesystem && !volume.formatOnly && (
            <TextField
              select
              fullWidth
              margin="normal"
              label={t`Hard disk action`}
              value={format ? "format" : "append"}
              disabled={submitting}
              onChange={(event) => volume.setFormat(event.target.value === "format")}
            >
              <MenuItem value="append">{t({ message: "APPEND", context: "Hard disk action" })}</MenuItem>
              <MenuItem value="format">{t({ message: "FORMAT", context: "Hard disk action" })}</MenuItem>
            </TextField>
          )}
          {format && <DiskFormatNotes volume={volume} submitting={submitting} />}
          <ScriptGroupSelect
            groups={format ? volume.formatGroups : volume.disks.scriptGroups}
            value={format ? volume.formatGroup : volume.scriptGroup.value}
            disabled={submitting}
            onChange={volume.scriptGroup.choose}
          />
          {!registered && (
            <TextField
              margin="normal"
              fullWidth
              label={t`Name`}
              placeholder={namePlaceholder}
              value={volume.name}
              disabled={submitting}
              onChange={(event) => volume.setName(event.target.value)}
            />
          )}
          {format && (
            <TextField
              required
              margin="normal"
              label={t`Confirm FORMAT device name`}
              fullWidth
              value={volume.confirmation}
              disabled={submitting}
              onChange={(event) => volume.setConfirmation(event.target.value)}
            />
          )}
          {volume.settingsMissing && <Feedback severity="error">{t`Device defaults are unavailable. Refresh devices to try again.`}</Feedback>}
          {seriesFields}
          <ArchiveCompressionSection value={volume.compression} disabled={submitting} onChange={volume.setCompression} />
        </>
      )}
    </>
  );
};

/** What a FORMAT erases: the existing data found on the disk and its partitions, and what it refuses. */
const DiskFormatNotes = ({ volume, submitting }: { volume: ArchiveVolume; submitting: boolean }) => {
  const signatures = volume.inspection.reply?.signatures ?? [];
  return (
    <>
      <Alert severity="warning">{t`FORMAT erases the whole Hard disk. Confirm its device name before starting.`}</Alert>
      <DiskSignatures signatures={signatures} />
      <DialogContentText sx={{ mt: 1 }}>
        {t`A Hard disk that is a member of a storage pool, a RAID or LVM, or that holds LUKS data is refused, and so is one whose filesystem is registered in the Library.`}
      </DialogContentText>
      {!volume.formatGroups.length && !submitting && <Feedback severity="error">{t`No Script group can format a Hard disk.`}</Feedback>}
    </>
  );
};

const DiskSignatures = ({ signatures }: { signatures: DiskSignature[] }) => {
  if (!signatures.length) return <DialogContentText sx={{ mt: 1 }}>{t`No existing data was found on this Hard disk.`}</DialogContentText>;
  return (
    <>
      <DialogContentText sx={{ mt: 1 }}>{t`The existing data on this disk will be erased:`}</DialogContentText>
      <Table size="small" aria-label={t`Existing data on this disk`}>
        <TableHead>
          <TableRow>
            <TableCell>{t`Type`}</TableCell>
            <TableCell>{t`UUID`}</TableCell>
            <TableCell>{t`Label`}</TableCell>
            <TableCell>{t`Offset`}</TableCell>
          </TableRow>
        </TableHead>
        <TableBody>
          {signatures.map((signature, index) => (
            <TableRow key={index}>
              <TableCell>{signature.type}</TableCell>
              <TableCell sx={{ overflowWrap: "anywhere" }}>{signature.uuid}</TableCell>
              <TableCell>{signature.label}</TableCell>
              <TableCell>{signature.offset}</TableCell>
            </TableRow>
          ))}
        </TableBody>
      </Table>
    </>
  );
};
