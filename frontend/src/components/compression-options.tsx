import { t } from "@lingui/core/macro";
import { Checkbox, FormControlLabel, MenuItem, TextField } from "@mui/material";
import { SettingsSection } from "@/components/settings-page";
import { CompressionLevel, CompressionOptions } from "@/entity";

export const maxWorkers = 256;
export const algorithms = ["zstd", "lz4"];
export const levels = [CompressionLevel.FASTEST, CompressionLevel.DEFAULT, CompressionLevel.BETTER, CompressionLevel.BEST];

export const algorithmName = (algorithm: string) => (algorithm === "lz4" ? t`LZ4` : t`Zstandard`);
export const levelName = (level: CompressionLevel) => {
  switch (level) {
    case CompressionLevel.FASTEST:
      return t`Fastest`;
    case CompressionLevel.BETTER:
      return t`Better`;
    case CompressionLevel.BEST:
      return t`Best`;
    default:
      return t`Default`;
  }
};

/** The error of a device's Compression choice, or an empty string when the service would accept it. */
export const compressionError = (value?: CompressionOptions): string => {
  if (!value) return "";
  if (value.workers !== undefined && (!Number.isInteger(value.workers) || value.workers < 1 || value.workers > maxWorkers)) {
    return t`Workers must be a whole number between 1 and 256.`;
  }
  if (value.algorithm !== undefined && !algorithms.includes(value.algorithm)) return t`Choose Zstandard or LZ4.`;
  if (value.level !== undefined && !levels.includes(value.level)) return t`Choose Fastest, Default, Better or Best.`;
  return "";
};

/** The error of a write's Compression choice, which must carry every field. */
export const concreteCompressionError = (value: CompressionOptions): string =>
  compressionError(value) || (value.workers === undefined ? t`Workers must be a whole number between 1 and 256.` : "");

/** A device's saved Compression layered over the built-in values, as the Archive Media step copies it. */
export const resolveCompression = (saved: CompressionOptions | undefined, builtin: CompressionOptions | undefined): CompressionOptions => ({
  enabled: saved?.enabled ?? builtin?.enabled ?? false,
  algorithm: saved?.algorithm ?? builtin?.algorithm ?? "zstd",
  level: saved?.level ?? builtin?.level ?? CompressionLevel.DEFAULT,
  workers: saved?.workers ?? builtin?.workers,
});

/** An Archive write's Compression switch, algorithm, level and workers; every field always has a value. */
export const CompressionOptionsFields = ({
  value,
  disabled,
  onChange,
}: {
  value: CompressionOptions;
  disabled?: boolean;
  onChange: (value: CompressionOptions) => void;
}) => {
  const workersError = concreteCompressionError({ workers: value.workers });
  return (
    <>
      <FormControlLabel
        control={<Checkbox checked={value.enabled ?? false} disabled={disabled} onChange={(_, enabled) => onChange({ ...value, enabled })} />}
        label={t`Compress files`}
      />
      <TextField
        select
        fullWidth
        margin="normal"
        label={t`Algorithm`}
        value={value.algorithm ?? "zstd"}
        disabled={disabled}
        onChange={(event) => onChange({ ...value, algorithm: event.target.value })}
      >
        {algorithms.map((entry) => (
          <MenuItem key={entry} value={entry}>
            {algorithmName(entry)}
          </MenuItem>
        ))}
      </TextField>
      <TextField
        select
        fullWidth
        margin="normal"
        label={t`Level`}
        value={value.level ?? CompressionLevel.DEFAULT}
        disabled={disabled}
        onChange={(event) => onChange({ ...value, level: Number(event.target.value) as CompressionLevel })}
      >
        {levels.map((entry) => (
          <MenuItem key={entry} value={entry}>
            {levelName(entry)}
          </MenuItem>
        ))}
      </TextField>
      <TextField
        fullWidth
        margin="normal"
        type="number"
        label={t`Workers`}
        value={value.workers ?? ""}
        disabled={disabled}
        slotProps={{ htmlInput: { min: 1, max: maxWorkers, step: 1 }, inputLabel: { shrink: true } }}
        error={!!workersError}
        helperText={workersError}
        onChange={(event) => onChange({ ...value, workers: event.target.value === "" ? undefined : Number(event.target.value) })}
      />
    </>
  );
};

/** The fields `next` changes from `current`. */
export const changedCompressionFields = (current: CompressionOptions, next: CompressionOptions): CompressionOptions => {
  const changed: CompressionOptions = {};
  for (const key of ["enabled", "algorithm", "level", "workers"] as const) {
    if (next[key] !== current[key]) Object.assign(changed, { [key]: next[key] });
  }
  return changed;
};

/** The collapsible Compression group of the Archive Media step, which every Tape, Volume and Disc write submits. */
export const ArchiveCompressionSection = ({
  value,
  disabled,
  onChange,
}: {
  value: CompressionOptions;
  disabled?: boolean;
  onChange: (value: CompressionOptions) => void;
}) => {
  const algorithm = algorithmName(value.algorithm ?? "zstd");
  const level = levelName(value.level ?? CompressionLevel.DEFAULT);
  const workers = String(value.workers ?? "");
  const summary = value.enabled ? t`On · ${algorithm} · ${level} · ${workers} workers` : t`Off`;
  return (
    <SettingsSection title={t`Compression`} collapsible hasError={!!concreteCompressionError(value)} description={summary}>
      <CompressionOptionsFields value={value} disabled={disabled} onChange={onChange} />
    </SettingsSection>
  );
};
