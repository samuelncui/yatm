import { t } from "@lingui/core/macro";
import { useState } from "react";
import { Alert, Autocomplete, Button, Checkbox, Chip, createFilterOptions, FormControl, Grid, LinearProgress, MenuItem, Stack, TextField } from "@mui/material";
import { useSettingsEditor } from "@/components/settings-editor";
import { SettingsField, SettingsNumberField } from "@/components/settings-field";
import { SettingsActions, SettingsEditorFeedback, SettingsSection } from "@/components/settings-page";
import {
  PreviewSettings,
  type PreviewGeneratorSettings,
  SettingsGroup,
  maxPreviewConcurrency,
  maxPreviewDimension,
  maxPreviewInputPixels,
  maxPreviewQuality,
  maxPreviewTimelineFrames,
  maxPreviewTimelinePixels,
  maxPreviewTimeoutSeconds,
  previewTimelineColumns,
} from "@/entity";
import { usePreviewGeneration } from "@/components/preview-policy-select";

export const PreviewSettingsBrowser = () => {
  const editor = useSettingsEditor(SettingsGroup.PREVIEW, PreviewSettings);
  const { cancel, dirty, draft, error, invalid, loading, reload, reject, save: saveDraft, saved, saving, setDraft, settings } = editor;
  const [selected, setSelected] = useState(0);
  const generation = usePreviewGeneration(!!draft, draft);
  const commandChanged = !!draft && draft.command !== settings?.command;
  const save = async () => {
    if (!draft || saving || loading) return;
    const validation = validatePreview(draft);
    if (validation) {
      reject(validation.message);
      setSelected(validation.index);
      return;
    }
    if (await saveDraft()) generation.reload();
  };
  const helperVersion = generation.capabilities?.version || t`unavailable`;
  const outputFormats = generation.capabilities?.outputFormats?.join(", ") ?? "";
  const activeSelected = draft ? Math.min(selected, Math.max(0, draft.generators.length - 1)) : 0;
  return (
    <>
      <SettingsEditorFeedback
        loading={loading}
        saving={saving}
        error={error}
        invalid={invalid}
        saved={saved}
        dirty={dirty}
        hasDraft={!!draft}
        onReload={reload}
      />
      <Stack
        component="form"
        noValidate
        spacing={2}
        onSubmit={(event) => {
          event.preventDefault();
          void save();
        }}
      >
        {draft && (
          <>
            <SettingsSection
              title={t`Generation`}
              description={t`Enablement changes apply when the next file starts. Existing Preview assets remain available.`}
            >
              <SettingsField
                label={t`Enable generation`}
                control={<Checkbox checked={draft.enabled} disabled={loading || saving} onChange={(_, enabled) => setDraft({ ...draft, enabled })} />}
              />
              {!generation.loading && (generation.error || !generation.capabilities?.available) && (
                <Feedback
                  severity="warning"
                  action={
                    generation.error ? (
                      <Button disabled={generation.loading || loading || saving || commandChanged} onClick={generation.reload}>
                        {t`Retry`}
                      </Button>
                    ) : undefined
                  }
                >
                  {generation.error || generation.capabilities?.reason || generation.reason}
                </Feedback>
              )}
            </SettingsSection>
            {draft.generators.length === 0 && <Alert severity="info">{t`No Preview generators are configured.`}</Alert>}
            {draft.generators.length > 0 && (
              <SettingsSection title={t`Output`} description={t`File routes, dimensions, format and quality are captured by new Jobs.`}>
                <Stack spacing={2}>
                  <Autocomplete
                    disableClearable
                    openOnFocus
                    disabled={loading || saving}
                    options={draft.generators.map((_, index) => index)}
                    value={activeSelected}
                    getOptionLabel={(index) => joinFacts([generatorLabel(draft, index), !draft.generators[index]?.enabled && t`Off`])}
                    filterOptions={createFilterOptions<number>({
                      stringify: (index) => generatorLabel(draft, index) + " " + draft.generators[index].extensions.map((entry) => entry.name).join(" "),
                    })}
                    onChange={(_, index) => setSelected(index)}
                    renderInput={(params) => <TextField {...params} label={t`Type`} />}
                  />
                  {draft.generators[activeSelected] && (
                    <GeneratorForm
                      key={activeSelected}
                      generator={draft.generators[activeSelected]}
                      label={generatorLabel(draft, activeSelected)}
                      supportedExtensions={
                        generation.capabilities?.inputExtensionsByKind?.[draft.generators[activeSelected].options.oneofKind ?? ""]?.extensions
                      }
                      disabled={loading || saving}
                      hasError={validateGenerators(draft)?.index === activeSelected}
                      onChange={(value) => {
                        setDraft({ ...draft, generators: draft.generators.map((existing, item) => (item === activeSelected ? value : existing)) });
                      }}
                    />
                  )}
                </Stack>
              </SettingsSection>
            )}
            <SettingsSection title={t`Advanced runtime`} collapsible hasError={!!validateRuntime(draft)} description={runtimeSummary(draft)}>
              <Grid container spacing={2}>
                <Grid size={{ xs: 12, lg: 8 }}>
                  <TextField
                    fullWidth
                    label={t`Executable`}
                    helperText={
                      commandChanged
                        ? t`Save to check this executable. Current capability results describe the saved executable.`
                        : t`Server command path or name. Leave empty to use yatm-preview beside the server, then PATH.`
                    }
                    value={draft.command}
                    disabled={loading || saving}
                    onChange={(event) => setDraft({ ...draft, command: event.target.value })}
                  />
                </Grid>
                <Grid size={{ xs: 12, sm: 6, lg: 4 }}>
                  <SettingsNumberField
                    label={t`Concurrency`}
                    helperText={t`Maximum files generating Previews at the same time. Higher values use more memory.`}
                    value={draft.concurrency}
                    max={maxPreviewConcurrency}
                    disabled={loading || saving}
                    onChange={(concurrency) => setDraft({ ...draft, concurrency })}
                  />
                </Grid>
                <Grid size={{ xs: 12, sm: 6, lg: 4 }}>
                  <SettingsNumberField
                    label={t`Timeout (seconds)`}
                    helperText={t`Maximum generation time per file, after it acquires a slot.`}
                    value={draft.timeoutSeconds}
                    max={maxPreviewTimeoutSeconds}
                    disabled={loading || saving}
                    onChange={(timeoutSeconds) => setDraft({ ...draft, timeoutSeconds })}
                  />
                </Grid>
                <Grid size={{ xs: 12, sm: 6, lg: 4 }}>
                  <SettingsNumberField
                    label={t`Maximum input pixels`}
                    helperText={t`Larger inputs are rejected before decoding; this is not the output size.`}
                    value={Number(draft.maxInputPixels)}
                    max={maxPreviewInputPixels}
                    disabled={loading || saving}
                    onChange={(value) => setDraft({ ...draft, maxInputPixels: BigInt(Number.isFinite(value) ? Math.trunc(value) : 0) })}
                  />
                </Grid>
              </Grid>
            </SettingsSection>
            <SettingsSection title={t`Supported formats`} collapsible hasError={!!generation.error}>
              <Stack spacing={1}>
                {generation.capabilities && (
                  <>
                    <div>
                      {joinFacts([
                        t`Helper ${helperVersion}`,
                        generation.capabilities.ffmpegVersion && `FFmpeg ${generation.capabilities.ffmpegVersion}`,
                        generation.capabilities.librawVersion && `LibRaw ${generation.capabilities.librawVersion}`,
                      ])}
                    </div>
                    {Object.entries(generation.capabilities.inputExtensionsByKind ?? {})
                      .sort(([a], [b]) => a.localeCompare(b))
                      .map(([kind, formats]) => {
                        const label = kindLabel(kind);
                        const extensions = formats.extensions.join(", ");
                        return <div key={kind}>{t`${label}: ${extensions}`}</div>;
                      })}
                    <div>{t`Output: ${outputFormats}`}</div>
                  </>
                )}
                {generation.loading && <LinearProgress aria-label={t`Checking Preview helper`} />}
                <Button
                  type="button"
                  sx={{ alignSelf: "flex-start" }}
                  disabled={loading || saving || generation.loading || commandChanged}
                  onClick={generation.reload}
                >
                  {t`Check saved executable again`}
                </Button>
              </Stack>
            </SettingsSection>
          </>
        )}
        <SettingsActions dirty={dirty} loading={loading} saving={saving} onCancel={cancel} />
      </Stack>
    </>
  );
};

const GeneratorForm = ({
  generator,
  label,
  supportedExtensions,
  disabled,
  hasError,
  onChange,
}: {
  generator: PreviewGeneratorSettings;
  label: string;
  supportedExtensions?: string[];
  disabled: boolean;
  hasError: boolean;
  onChange: (value: PreviewGeneratorSettings) => void;
}) => {
  const { options } = generator;
  if (!options.oneofKind) return <Alert severity="warning">{t`This preview type has no supported settings.`}</Alert>;
  const value = options.oneofKind === "image" ? options.image : options.video;
  const change = (field: string, next: string | number) => {
    const nextOptions =
      options.oneofKind === "image"
        ? { oneofKind: "image" as const, image: { ...options.image, [field]: next } }
        : { oneofKind: "video" as const, video: { ...options.video, [field]: next } };
    onChange({ ...generator, options: nextOptions });
  };
  const dimensions =
    options.oneofKind === "image"
      ? [
          { field: "maxWidth", label: t`Maximum width (px)`, value: options.image.maxWidth },
          { field: "maxHeight", label: t`Maximum height (px)`, value: options.image.maxHeight },
        ]
      : [
          { field: "posterWidth", label: t`Poster width (px)`, value: options.video.posterWidth },
          { field: "posterHeight", label: t`Poster height (px)`, value: options.video.posterHeight },
          { field: "timelineWidth", label: t`Timeline tile width (px)`, value: options.video.timelineWidth },
          { field: "timelineHeight", label: t`Timeline tile height (px)`, value: options.video.timelineHeight },
        ];
  return (
    <FormControl component="fieldset" fullWidth disabled={disabled} aria-label={label}>
      <Stack spacing={2}>
        <SettingsField
          label={t`Enabled`}
          control={<Checkbox checked={generator.enabled} disabled={disabled} onChange={(_, enabled) => onChange({ ...generator, enabled })} />}
        />
        <Grid container spacing={2}>
          {dimensions.map(({ field, label, value }) => (
            <Grid key={field} size={{ xs: 12, sm: 6, lg: 3 }}>
              <SettingsNumberField label={label} value={value} max={maxPreviewDimension} disabled={disabled} onChange={(next) => change(field, next)} />
            </Grid>
          ))}
          <Grid size={{ xs: 12, sm: 6, lg: 3 }}>
            <TextField
              select
              fullWidth
              disabled={disabled}
              label={t`Output format`}
              value={value.format}
              onChange={(event) => change("format", event.target.value)}
            >
              <MenuItem value="webp">WebP</MenuItem>
              <MenuItem value="jpg">JPEG</MenuItem>
              {value.format === "jpeg" && <MenuItem value="jpeg">JPEG</MenuItem>}
              <MenuItem value="png">PNG</MenuItem>
            </TextField>
          </Grid>
          <Grid size={{ xs: 12, sm: 6, lg: 3 }}>
            <SettingsNumberField
              label={t`Quality`}
              value={value.quality}
              max={maxPreviewQuality}
              disabled={disabled || value.format === "png"}
              helperText={value.format === "png" ? t`PNG is lossless; quality does not apply.` : undefined}
              onChange={(next) => change("quality", next)}
            />
          </Grid>
        </Grid>
        <SettingsSection
          title={t`Advanced output`}
          collapsible
          hasError={hasError}
          description={extensionsSummary(generator.extensions.filter((entry) => entry.enabled).map((entry) => entry.name))}
        >
          {options.oneofKind === "video" && (
            <Alert severity="info">
              {t`Samples cover the whole video. The minimum interval and maximum frame count limit sampling; available keyframes may produce fewer samples.`}
            </Alert>
          )}
          {options.oneofKind === "video" && (
            <Grid container spacing={2}>
              <Grid size={{ xs: 12, sm: 6, lg: 3 }}>
                <SettingsNumberField
                  label={t`Minimum sampling interval (seconds)`}
                  value={options.video.timelineIntervalSeconds}
                  max={2147483647}
                  disabled={disabled}
                  onChange={(next) => change("timelineIntervalSeconds", next)}
                />
              </Grid>
              <Grid size={{ xs: 12, sm: 6, lg: 3 }}>
                <SettingsNumberField
                  label={t`Maximum timeline frames`}
                  value={options.video.timelineMaxFrames}
                  max={maxPreviewTimelineFrames}
                  disabled={disabled}
                  onChange={(next) => change("timelineMaxFrames", next)}
                />
              </Grid>
            </Grid>
          )}
          <Autocomplete
            multiple
            freeSolo
            clearOnBlur
            disableCloseOnSelect
            disabled={disabled}
            options={[...new Set([...(supportedExtensions ?? []), ...generator.extensions.map((entry) => entry.name)])]}
            value={generator.extensions.filter((entry) => entry.enabled).map((entry) => entry.name)}
            onChange={(_, names, reason) => {
              const selected = new Set(names.map((name) => name.trim().toLowerCase().replace(/^\./, "")).filter(Boolean));
              const existing = new Set(generator.extensions.map((entry) => entry.name));
              onChange({
                ...generator,
                extensions: [
                  ...generator.extensions
                    .filter((entry) => reason !== "clear" || !entry.enabled)
                    .map((entry) => ({ ...entry, enabled: selected.has(entry.name) })),
                  ...[...selected].filter((name) => !existing.has(name)).map((name) => ({ name, enabled: true })),
                ],
              });
            }}
            renderOption={(props, option, { selected }) => (
              <li {...props} key={option}>
                <Checkbox checked={selected} tabIndex={-1} disableRipple />
                {withRemark(option, !supportedExtensions?.includes(option) && t`unconfirmed`)}
              </li>
            )}
            renderValue={(values, getItemProps) =>
              values.map((value, index) => {
                const { key, ...props } = getItemProps({ index });
                return (
                  <Chip
                    key={key}
                    {...props}
                    aria-disabled={disabled || undefined}
                    onDelete={disabled ? undefined : () => onChange({ ...generator, extensions: generator.extensions.filter((entry) => entry.name !== value) })}
                    onKeyDown={(event) => {
                      // Let Chip own deletion instead of Autocomplete turning it into an uncheck.
                      if (event.key === "Backspace" || event.key === "Delete") event.stopPropagation();
                    }}
                    label={value}
                    color={supportedExtensions?.includes(value) ? "default" : "warning"}
                  />
                );
              })
            }
            renderInput={(params) => <TextField {...params} label={t`File extensions`} />}
          />
        </SettingsSection>
      </Stack>
    </FormControl>
  );
};

const extensionsSummary = (extensions: string[]): string => {
  if (!extensions.length) return t`No file extensions`;
  const names = extensions.slice(0, 6).join(", ");
  const more = String(extensions.length - 6);
  return extensions.length > 6 ? t`Extensions: ${names} and ${more} more` : t`Extensions: ${names}`;
};

const kindLabel = (kind: string): string => (kind === "image" ? t`Image` : kind === "video" ? t`Video` : kind);

const runtimeSummary = (settings: PreviewSettings): string => {
  const concurrency = String(settings.concurrency);
  const timeoutSeconds = String(settings.timeoutSeconds);
  const maxInputPixels = String(settings.maxInputPixels);
  return t`Concurrency ${concurrency}, timeout ${timeoutSeconds} seconds, maximum input ${maxInputPixels} pixels`;
};

const generatorLabel = (settings: PreviewSettings, index: number): string => {
  const generator = settings.generators[index];
  if (!generator) return "";
  const kind = generator.options.oneofKind;
  const name = kind === "image" ? t`Image` : kind === "video" ? t`Video` : t`Unsupported type`;
  if (settings.generators.filter((entry) => entry.options.oneofKind === kind).length < 2) return name;
  return withRemark(name, generator.extensions.map((entry) => entry.name).join(", "));
};

const validatePreview = (settings: PreviewSettings): { index: number; message: string } | undefined => {
  const runtime = validateRuntime(settings);
  return runtime ? { index: 0, message: runtime } : validateGenerators(settings);
};

// Runtime limits are validated separately so only their own section reports an error.
const validateRuntime = (settings: PreviewSettings): string => {
  if (!Number.isInteger(settings.concurrency) || settings.concurrency < 1 || settings.concurrency > maxPreviewConcurrency) {
    const max = String(maxPreviewConcurrency);
    return t`Concurrency must be between 1 and ${max}.`;
  }
  if (!Number.isInteger(settings.timeoutSeconds) || settings.timeoutSeconds < 1 || settings.timeoutSeconds > maxPreviewTimeoutSeconds) {
    const max = String(maxPreviewTimeoutSeconds);
    return t`Timeout must be between 1 and ${max} seconds.`;
  }
  if (settings.maxInputPixels < 1n || settings.maxInputPixels > BigInt(maxPreviewInputPixels)) {
    const max = String(maxPreviewInputPixels);
    return t`Maximum input pixels must be between 1 and ${max}.`;
  }
  return "";
};

const validateGenerators = (settings: PreviewSettings): { index: number; message: string } | undefined => {
  const extensions = new Set<string>();
  for (const [index, generator] of settings.generators.entries()) {
    const invalid = (message: string) => {
      const label = generatorLabel(settings, index);
      return { index, message: t`${label}: ${message}` };
    };
    if (!generator.extensions.length) return invalid(t`Enter at least one file extension.`);
    for (const entry of generator.extensions) {
      const extension = entry.name.trim().toLowerCase().replace(/^\./, "");
      if (!extension || /[/\\,\s]/.test(extension)) return invalid(t`Enter a valid file extension.`);
      if (extensions.has(extension)) return invalid(t`The extension "${extension}" is assigned more than once.`);
      extensions.add(extension);
    }
    const { options } = generator;
    if (!options.oneofKind) return invalid(t`Choose supported preview settings.`);
    const values = options.oneofKind === "image" ? options.image : options.video;
    for (const [field, value] of Object.entries(values)) {
      if (typeof value === "string" && !value.trim()) return invalid(t`Complete all required fields.`);
      if (typeof value !== "number") continue;
      const limit =
        field === "quality"
          ? maxPreviewQuality
          : field === "timelineMaxFrames"
            ? maxPreviewTimelineFrames
            : field === "timelineIntervalSeconds"
              ? 2147483647
              : maxPreviewDimension;
      if (!Number.isInteger(value) || value < 1 || value > limit) return invalid(t`Enter valid dimensions, quality and sampling values.`);
    }
    if (options.oneofKind === "video") {
      const video = options.video;
      const columns = Math.min(video.timelineMaxFrames, previewTimelineColumns);
      const rows = Math.ceil(video.timelineMaxFrames / columns);
      if (columns * rows * video.timelineWidth * video.timelineHeight > maxPreviewTimelinePixels)
        return invalid(t`Reduce the timeline tile size or maximum frames to stay within 100 million pixels.`);
    }
  }
  return undefined;
};
import { Feedback } from "@/components/feedback";
import { joinFacts, withRemark } from "@/tools";
