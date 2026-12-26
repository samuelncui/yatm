import { t } from "@lingui/core/macro";
import { MenuItem, TextField } from "@mui/material";
import { TapeRecordMode, type MediaProfile, type TarFormat, maxTarRecordBytes, tarRecordUnit } from "@/entity";
import { tapeProfileFor } from "./tape-format";
import { validateConcreteTarFormat } from "./tar-format";

const unit = String(tarRecordUnit);

/**
 * What a Media Scan needs to read a Tape the Library has no record of. It lives in the form only:
 * the key is never stored in a preference.
 */
export type TapeReadInput = { format: "" | "ltfs_v1" | "tar_pax_v1"; options: TarFormat; key: string };

export const emptyTapeRead: TapeReadInput = { format: "", options: {}, key: "" };

const keyPattern = /^v1:[0-9a-fA-F]{64}$/;
const keyError = (input: TapeReadInput) => (input.key.trim() && !keyPattern.test(input.key.trim()) ? t`The key is v1: followed by 64 hex digits.` : "");

export function tapeReadComplete(input: TapeReadInput) {
  if (!input.format || keyError(input)) return false;
  if (input.format === "ltfs_v1") return true;
  const options = input.options;
  return !!options.recordMode && !validateConcreteTarFormat(options) && !!input.key.trim();
}

/** The Tape target's profile; the Library's record, when there is one, makes it unnecessary. */
export function tapeReadProfile(input: TapeReadInput): MediaProfile {
  const tar = input.format === "tar_pax_v1" ? { recordMode: input.options.recordMode, recordBytes: input.options.recordBytes } : undefined;
  return tapeProfileFor(input.format, tar, input.key.trim());
}

export const ScanTapeReadFields = ({ value, disabled, onChange }: { value: TapeReadInput; disabled?: boolean; onChange: (value: TapeReadInput) => void }) => {
  const tar = value.format === "tar_pax_v1";
  const sizeError = value.options.recordBytes === undefined ? "" : validateConcreteTarFormat(value.options);
  const error = keyError(value);
  return (
    <>
      <TextField
        select
        required
        label={t`Tape format`}
        value={value.format}
        disabled={disabled}
        helperText={t`The Library has no record of this Tape. Take these values from your Library export.`}
        onChange={(event) => onChange({ ...value, format: event.target.value as TapeReadInput["format"] })}
      >
        <MenuItem value="ltfs_v1">LTFS</MenuItem>
        <MenuItem value="tar_pax_v1">Tar</MenuItem>
      </TextField>
      {tar && (
        <>
          <TextField
            select
            required
            label={t`Record mode`}
            value={value.options.recordMode ?? ""}
            disabled={disabled}
            onChange={(event) => onChange({ ...value, options: { ...value.options, recordMode: Number(event.target.value) } })}
          >
            <MenuItem value={TapeRecordMode.FIXED}>{t({ message: "Fixed", context: "Record mode" })}</MenuItem>
            <MenuItem value={TapeRecordMode.VARIABLE}>{t({ message: "Variable", context: "Record mode" })}</MenuItem>
          </TextField>
          <TextField
            required
            type="number"
            label={t`Record size (bytes)`}
            value={value.options.recordBytes ?? ""}
            disabled={disabled}
            slotProps={{ htmlInput: { min: tarRecordUnit, max: maxTarRecordBytes, step: tarRecordUnit } }}
            error={!!sizeError}
            helperText={sizeError || t`Sizes must be aligned to ${unit} bytes.`}
            onChange={(event) =>
              onChange({ ...value, options: { ...value.options, recordBytes: event.target.value === "" ? undefined : Number(event.target.value) } })
            }
          />
        </>
      )}
      {!!value.format && (
        <TextField
          required={tar}
          type="password"
          label={t`Encryption key`}
          value={value.key}
          disabled={disabled}
          error={!!error}
          helperText={error || t`From the Tape's Media profile in your Library export.`}
          slotProps={{ htmlInput: { autoComplete: "off" } }}
          onChange={(event) => onChange({ ...value, key: event.target.value })}
        />
      )}
    </>
  );
};
