import { t } from "@lingui/core/macro";
import { MenuItem, TextField } from "@mui/material";
import { TarFormat, TapeRecordMode, defaultTarRecordBytes, defaultTarRecordMode, maxTarRecordBytes, tarRecordUnit } from "@/entity";

/** The tar record options a device without saved values uses. */
export const builtInTarFormat: TarFormat = { recordMode: defaultTarRecordMode, recordBytes: defaultTarRecordBytes };
const defaultKib = String(defaultTarRecordBytes / 1024);
const defaultBytes = String(defaultTarRecordBytes);
const unit = String(tarRecordUnit);

/**
 * Edits tar record options. Device settings preserve absent fields; with `concrete`, the options
 * are a FORMAT's copied values, so every field has a value and none can be unset.
 */
export const TarFormatFields = ({
  value,
  disabled,
  concrete,
  onChange,
}: {
  value: TarFormat;
  disabled?: boolean;
  concrete?: boolean;
  onChange: (value: TarFormat) => void;
}) => {
  // A FORMAT's options must carry a record size, so an empty field is an error there.
  const sizeError = concrete ? validateConcreteTarFormat(value) : recordSizeError(value.recordBytes);
  return (
    <>
      <TextField
        select
        slotProps={{ select: { displayEmpty: true }, inputLabel: { shrink: true } }}
        fullWidth
        label={t`Record mode`}
        // Unset means the built-in mode, so it shows as that mode rather than as a separate entry.
        value={value.recordMode ?? defaultTarRecordMode}
        helperText={concrete ? undefined : t`New tar FORMAT uses this unless the FORMAT overrides it.`}
        disabled={disabled}
        onChange={(event) => onChange({ ...value, recordMode: Number(event.target.value) })}
      >
        <MenuItem value={TapeRecordMode.FIXED}>{t({ message: "Fixed", context: "Record mode" })}</MenuItem>
        <MenuItem value={TapeRecordMode.VARIABLE}>{t({ message: "Variable", context: "Record mode" })}</MenuItem>
      </TextField>
      <TextField
        fullWidth
        type="number"
        label={t`Record size (bytes)`}
        placeholder={`${defaultTarRecordBytes} (${defaultKib} KiB)`}
        value={value.recordBytes ?? ""}
        disabled={disabled}
        slotProps={{ htmlInput: { min: tarRecordUnit, max: maxTarRecordBytes, step: tarRecordUnit }, inputLabel: { shrink: true } }}
        error={!!sizeError}
        helperText={
          sizeError ||
          (concrete
            ? t`Sizes must be aligned to ${unit} bytes.`
            : t`Defaults to ${defaultKib} KiB (${defaultBytes} bytes) unless set for the device or FORMAT. Sizes must be aligned to ${unit} bytes.`)
        }
        onChange={(event) => onChange({ ...value, recordBytes: event.target.value === "" ? undefined : Number(event.target.value) })}
      />
    </>
  );
};

const recordSizeError = (size?: number): string => {
  if (size === undefined || (Number.isInteger(size) && size >= tarRecordUnit && size <= maxTarRecordBytes && size % tarRecordUnit === 0)) return "";
  const maxBytes = String(maxTarRecordBytes);
  const maxMib = String(maxTarRecordBytes / 1048576);
  return t`Record size must be a multiple of ${unit} bytes between ${unit} and ${maxBytes} (${maxMib} MiB).`;
};

export const validateTarFormat = (value: TarFormat): string => recordSizeError(value.recordBytes);
/** Validates a FORMAT's options, which must carry a record size. */
export const validateConcreteTarFormat = (value: TarFormat): string => recordSizeError(value.recordBytes ?? NaN);
