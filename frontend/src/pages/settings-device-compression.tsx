import { t } from "@lingui/core/macro";
import { Button, Checkbox, MenuItem, Stack, TextField } from "@mui/material";
import { algorithmName, algorithms, compressionError, frameSizeHelp, levelName, levels, maxFrameSizeMib, maxWorkers } from "@/components/compression-options";
import { SettingsField } from "@/components/settings-field";
import { CompressionLevel, CompressionOptions } from "@/entity";

/**
 * A Tape device's Compression switch, algorithm, level, workers and frame size. A field the device does not
 * set shows the server's built-in value and Reset to built-in makes it absent again.
 */
export const DeviceCompressionFields = ({
  value,
  builtin,
  disabled,
  onChange,
}: {
  value: CompressionOptions | undefined;
  builtin: CompressionOptions | undefined;
  disabled: boolean;
  onChange: (value: CompressionOptions | undefined) => void;
}) => {
  const current = value ?? CompressionOptions.create();
  const set = (next: CompressionOptions) => onChange(Object.values(next).every((field) => field === undefined) ? undefined : next);
  const reset = (label: string, field: keyof CompressionOptions) => (
    <Button
      type="button"
      size="small"
      disabled={disabled || current[field] === undefined}
      aria-label={t`Reset ${label} to built-in`}
      onClick={() => set({ ...current, [field]: undefined })}
    >
      {t`Reset to built-in`}
    </Button>
  );
  const algorithm = current.algorithm ?? builtin?.algorithm ?? "zstd";
  const level = current.level ?? builtin?.level ?? CompressionLevel.DEFAULT;
  const builtinAlgorithm = algorithmName(builtin?.algorithm ?? "zstd");
  const builtinLevel = levelName(builtin?.level ?? CompressionLevel.DEFAULT);
  const builtinSwitch = builtin?.enabled ? t`On` : t`Off`;
  const builtinWorkers = builtin?.workers ?? "";
  const builtinFrameSize = builtin?.frameSizeMib ?? "";
  const labels = { enabled: t`Compression`, algorithm: t`Algorithm`, level: t`Level`, workers: t`Workers`, frameSizeMib: t`Frame size (MiB)` };
  const workersError = compressionError({ workers: current.workers });
  const frameSizeError = compressionError({ frameSizeMib: current.frameSizeMib });
  return (
    <>
      <Stack direction="row" useFlexGap spacing={1} sx={{ alignItems: "flex-start", justifyContent: "space-between" }}>
        <SettingsField
          label={labels.enabled}
          description={t`Built-in: ${builtinSwitch}`}
          control={
            <Checkbox checked={current.enabled ?? builtin?.enabled ?? false} disabled={disabled} onChange={(_, enabled) => set({ ...current, enabled })} />
          }
        />
        {reset(labels.enabled, "enabled")}
      </Stack>
      <Stack direction="row" useFlexGap spacing={1} sx={{ alignItems: "flex-start" }}>
        <TextField
          select
          fullWidth
          label={labels.algorithm}
          value={algorithm}
          disabled={disabled}
          helperText={t`Built-in: ${builtinAlgorithm}`}
          onChange={(event) => set({ ...current, algorithm: event.target.value })}
        >
          {algorithms.map((entry) => (
            <MenuItem key={entry} value={entry}>
              {algorithmName(entry)}
            </MenuItem>
          ))}
        </TextField>
        {reset(labels.algorithm, "algorithm")}
      </Stack>
      <Stack direction="row" useFlexGap spacing={1} sx={{ alignItems: "flex-start" }}>
        <TextField
          select
          fullWidth
          label={labels.level}
          value={level}
          disabled={disabled}
          helperText={t`Built-in: ${builtinLevel}`}
          onChange={(event) => set({ ...current, level: Number(event.target.value) as CompressionLevel })}
        >
          {levels.map((entry) => (
            <MenuItem key={entry} value={entry}>
              {levelName(entry)}
            </MenuItem>
          ))}
        </TextField>
        {reset(labels.level, "level")}
      </Stack>
      <Stack direction="row" useFlexGap spacing={1} sx={{ alignItems: "flex-start" }}>
        <TextField
          fullWidth
          size="small"
          type="number"
          label={labels.workers}
          placeholder={String(builtinWorkers)}
          value={current.workers ?? ""}
          disabled={disabled}
          slotProps={{ htmlInput: { min: 1, max: maxWorkers, step: 1 }, inputLabel: { shrink: true } }}
          error={!!workersError}
          helperText={workersError || t`Built-in: ${builtinWorkers}`}
          onChange={(event) => set({ ...current, workers: event.target.value === "" ? undefined : Number(event.target.value) })}
        />
        {reset(labels.workers, "workers")}
      </Stack>
      <Stack direction="row" useFlexGap spacing={1} sx={{ alignItems: "flex-start" }}>
        <TextField
          fullWidth
          size="small"
          type="number"
          label={labels.frameSizeMib}
          placeholder={String(builtinFrameSize)}
          value={current.frameSizeMib ?? ""}
          disabled={disabled}
          slotProps={{ htmlInput: { min: 1, max: maxFrameSizeMib, step: 1 }, inputLabel: { shrink: true } }}
          error={!!frameSizeError}
          helperText={
            frameSizeError || (
              <>
                {t`Built-in: ${builtinFrameSize}`}
                <br />
                {frameSizeHelp()}
              </>
            )
          }
          onChange={(event) => set({ ...current, frameSizeMib: event.target.value === "" ? undefined : Number(event.target.value) })}
        />
        {reset(labels.frameSizeMib, "frameSizeMib")}
      </Stack>
    </>
  );
};
