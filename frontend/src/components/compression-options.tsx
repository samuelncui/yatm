import { t } from "@lingui/core/macro";
import { MenuItem, TextField } from "@mui/material";
import { CheckboxField } from "@/components/settings-field";
import { SettingsSection } from "@/components/settings-page";
import { CompressionLevel, CompressionOptions, maxCompressionFrameMib, maxCompressionWorkers } from "@/entity";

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

const outside = (value: number, max: number) => !Number.isInteger(value) || value < 1 || value > max;
const workersIssue = () => {
  const max = String(maxCompressionWorkers);
  return t`Workers must be a whole number between 1 and ${max}.`;
};
const frameSizeIssue = () => {
  const max = String(maxCompressionFrameMib);
  return t`Frame size must be a whole number of MiB between 1 and ${max}.`;
};

/** What the frame size limits and costs, beside its field. */
export const frameSizeHelp = () =>
  t`The most content in one frame. A tar Tape uses it with Compression off, too. Compressing holds up to (workers + 3) × 2 × this size in memory.`;

/** The error of a device's Compression choice, or an empty string when the service would accept it. */
export const compressionError = (value?: CompressionOptions): string => {
  if (!value) return "";
  if (value.workers !== undefined && outside(value.workers, maxCompressionWorkers)) return workersIssue();
  if (value.frameSizeMib !== undefined && outside(value.frameSizeMib, maxCompressionFrameMib)) return frameSizeIssue();
  if (value.algorithm !== undefined && !algorithms.includes(value.algorithm)) return t`Choose Zstandard or LZ4.`;
  if (value.level !== undefined && !levels.includes(value.level)) return t`Choose Fastest, Default, Better or Best.`;
  return "";
};

/** The error of a write's Compression choice, which must carry every field. */
export const concreteCompressionError = (value: CompressionOptions): string =>
  compressionError(value) || (value.workers === undefined ? workersIssue() : value.frameSizeMib === undefined ? frameSizeIssue() : "");

/** A device's saved Compression layered over the built-in values, as the Archive Media step copies it. */
export const resolveCompression = (saved: CompressionOptions | undefined, builtin: CompressionOptions | undefined): CompressionOptions => ({
  enabled: saved?.enabled ?? builtin?.enabled ?? false,
  algorithm: saved?.algorithm ?? builtin?.algorithm ?? "zstd",
  level: saved?.level ?? builtin?.level ?? CompressionLevel.DEFAULT,
  workers: saved?.workers ?? builtin?.workers,
  frameSizeMib: saved?.frameSizeMib ?? builtin?.frameSizeMib,
});

/** An Archive write's Compression switch, algorithm, level, workers and frame size; every field always has a value. */
export const CompressionOptionsFields = ({
  value,
  disabled,
  onChange,
}: {
  value: CompressionOptions;
  disabled?: boolean;
  onChange: (value: CompressionOptions) => void;
}) => {
  const workersError = value.workers === undefined ? workersIssue() : compressionError({ workers: value.workers });
  const frameSizeError = value.frameSizeMib === undefined ? frameSizeIssue() : compressionError({ frameSizeMib: value.frameSizeMib });
  return (
    <>
      <CheckboxField label={t`Compress files`} checked={value.enabled ?? false} disabled={disabled} onChange={(enabled) => onChange({ ...value, enabled })} />
      <TextField
        select
        fullWidth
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
        type="number"
        label={t`Workers`}
        value={value.workers ?? ""}
        disabled={disabled}
        slotProps={{ htmlInput: { min: 1, max: maxCompressionWorkers, step: 1 }, inputLabel: { shrink: true } }}
        error={!!workersError}
        helperText={workersError}
        onChange={(event) => onChange({ ...value, workers: event.target.value === "" ? undefined : Number(event.target.value) })}
      />
      <TextField
        fullWidth
        type="number"
        label={t`Frame size (MiB)`}
        value={value.frameSizeMib ?? ""}
        disabled={disabled}
        slotProps={{ htmlInput: { min: 1, max: maxCompressionFrameMib, step: 1 }, inputLabel: { shrink: true } }}
        error={!!frameSizeError}
        helperText={frameSizeError || frameSizeHelp()}
        onChange={(event) => onChange({ ...value, frameSizeMib: event.target.value === "" ? undefined : Number(event.target.value) })}
      />
    </>
  );
};

/** What a collapsed Compression section does with files, for its header. */
export const compressionSummary = (value: CompressionOptions): string => {
  const algorithm = algorithmName(value.algorithm ?? "zstd");
  const level = levelName(value.level ?? CompressionLevel.DEFAULT);
  const workers = String(value.workers ?? "");
  return value.enabled ? t`On · ${algorithm} · ${level} · ${workers} workers` : t`Off`;
};

/** The fields `next` changes from `current`. */
export const changedCompressionFields = (current: CompressionOptions, next: CompressionOptions): CompressionOptions => {
  const changed: CompressionOptions = {};
  for (const key of ["enabled", "algorithm", "level", "workers", "frameSizeMib"] as const) {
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
  return (
    <SettingsSection title={t`Compression`} collapsible hasError={!!concreteCompressionError(value)} description={compressionSummary(value)}>
      <CompressionOptionsFields value={value} disabled={disabled} onChange={onChange} />
    </SettingsSection>
  );
};
