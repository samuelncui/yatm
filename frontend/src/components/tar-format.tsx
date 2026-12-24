import { t } from "@lingui/core/macro";
import { MenuItem, TextField } from "@mui/material";
import { TarFormat, TapeRecordMode } from "@/entity";

/** The largest tar record the service accepts. */
export const maxRecordBytes = 4194304;
/** The tar record options a device without saved values uses. */
export const builtInTarFormat: TarFormat = { recordMode: TapeRecordMode.VARIABLE, recordBytes: 524288 };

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
        // Unset means Variable, so it shows as Variable rather than as a separate entry.
        value={value.recordMode ?? TapeRecordMode.VARIABLE}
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
        placeholder="524288 (512 KiB)"
        value={value.recordBytes ?? ""}
        disabled={disabled}
        slotProps={{ htmlInput: { min: 512, max: maxRecordBytes, step: 512 }, inputLabel: { shrink: true } }}
        error={!!sizeError}
        helperText={
          sizeError ||
          (concrete
            ? t`Sizes must be aligned to 512 bytes.`
            : t`Defaults to 512 KiB (524288 bytes) unless set for the device or FORMAT. Sizes must be aligned to 512 bytes.`)
        }
        onChange={(event) => onChange({ ...value, recordBytes: event.target.value === "" ? undefined : Number(event.target.value) })}
      />
    </>
  );
};

const recordSizeError = (size?: number): string =>
  size !== undefined && (!Number.isInteger(size) || size < 512 || size > maxRecordBytes || size % 512 !== 0)
    ? t`Record size must be a multiple of 512 bytes between 512 and 4194304 (4 MiB).`
    : "";

export const validateTarFormat = (value: TarFormat): string => recordSizeError(value.recordBytes);
/** Validates a FORMAT's options, which must carry a record size. */
export const validateConcreteTarFormat = (value: TarFormat): string => recordSizeError(value.recordBytes ?? NaN);
