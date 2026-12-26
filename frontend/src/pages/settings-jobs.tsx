import { t } from "@lingui/core/macro";
import { Grid, Stack } from "@mui/material";
import { useSettingsEditor } from "@/components/settings-editor";
import { SettingsNumberField } from "@/components/settings-field";
import { SettingsActions, SettingsEditorFeedback, SettingsSection } from "@/components/settings-page";
import {
  JobExecutionSettings,
  JobSettings,
  SettingsGroup,
  maxBufferMemoryMib,
  maxDiskTurnMib,
  maxJobBufferItems,
  minBufferMemoryMib,
  minBufferTurns,
  minJobFlushIntervalMs,
} from "@/entity";

// Mirrors the service's rule that a result batch never exceeds the queue that feeds it.
const validateExecution = (execution: JobExecutionSettings): string =>
  execution.writeBatchSize > execution.writeBufferMax ? t`Results per update must not exceed queued results.` : "";

// Mirrors the service's rule that the buffer memory holds at least four turns.
const validateMemory = (execution: JobExecutionSettings): string =>
  execution.bufferMemoryMib < minBufferTurns * execution.diskTurnMib ? t`Buffer memory must hold at least four disk turns.` : "";

/** The Executor's pipeline limits: what an attempt batches, buffers and flushes while it runs. */
export const JobSettingsBrowser = () => {
  const editor = useSettingsEditor(SettingsGroup.JOB, JobSettings);
  const { cancel, dirty, draft, error, invalid, loading, reload, reject, save: saveDraft, saved, saving, setDraft } = editor;
  const execution = draft?.execution;
  const changeExecution = (changes: Partial<JobExecutionSettings>) =>
    setDraft((value) => (value?.execution ? { ...value, execution: { ...value.execution, ...changes } } : value));
  const validation = execution ? validateExecution(execution) : "";
  const memoryValidation = execution ? validateMemory(execution) : "";
  const save = async () => {
    if (!execution || saving || loading) return;
    if (validation || memoryValidation) {
      reject(validation || memoryValidation);
      return;
    }
    await saveDraft();
  };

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
        {execution && (
          <SettingsSection title={t`Pipeline limits`}>
            <Grid container spacing={2}>
              <Grid size={{ xs: 12, sm: 6, lg: 4 }}>
                <SettingsNumberField
                  label={t`Manifest batch (items)`}
                  helperText={t`Items per manifest page.`}
                  value={execution.readBatch}
                  disabled={loading || saving}
                  onChange={(readBatch) => changeExecution({ readBatch })}
                />
              </Grid>
              <Grid size={{ xs: 12, sm: 6, lg: 4 }}>
                <SettingsNumberField
                  label={t`Queued read items`}
                  helperText={t`Maximum queued reads.`}
                  disabled={loading || saving}
                  value={execution.readBufferMax}
                  max={maxJobBufferItems}
                  onChange={(readBufferMax) => changeExecution({ readBufferMax })}
                />
              </Grid>
              <Grid size={{ xs: 12, sm: 6, lg: 4 }}>
                <SettingsNumberField
                  label={t`Queued results`}
                  helperText={t`Maximum results waiting to be recorded.`}
                  disabled={loading || saving}
                  value={execution.writeBufferMax}
                  max={maxJobBufferItems}
                  onChange={(writeBufferMax) => changeExecution({ writeBufferMax })}
                />
              </Grid>
              <Grid size={{ xs: 12, sm: 6, lg: 4 }}>
                <SettingsNumberField
                  label={t`Results per update`}
                  helperText={validation || t`Maximum results in one update.`}
                  error={!!validation}
                  disabled={loading || saving}
                  value={execution.writeBatchSize}
                  onChange={(writeBatchSize) => changeExecution({ writeBatchSize })}
                />
              </Grid>
              <Grid size={{ xs: 12, sm: 6, lg: 4 }}>
                <SettingsNumberField
                  label={t`Result flush interval (ms)`}
                  helperText={t`Maximum wait before an update, in milliseconds.`}
                  disabled={loading || saving}
                  value={execution.flushIntervalMs}
                  min={minJobFlushIntervalMs}
                  onChange={(flushIntervalMs) => changeExecution({ flushIntervalMs })}
                />
              </Grid>
            </Grid>
          </SettingsSection>
        )}
        {execution && (
          <SettingsSection title={t`File reads and writes`}>
            <Grid container spacing={2}>
              <Grid size={{ xs: 12, sm: 6, lg: 4 }}>
                <SettingsNumberField
                  label={t`Disk turn (MiB)`}
                  helperText={t`What one file reads or writes on a disk before another file's turn.`}
                  disabled={loading || saving}
                  value={execution.diskTurnMib}
                  max={maxDiskTurnMib}
                  onChange={(diskTurnMib) => changeExecution({ diskTurnMib })}
                />
              </Grid>
              <Grid size={{ xs: 12, sm: 6, lg: 4 }}>
                <SettingsNumberField
                  label={t`Buffer memory (MiB)`}
                  helperText={
                    memoryValidation || t`Memory for file content per running operation. More of it keeps a Tape moving through longer pauses of a disk.`
                  }
                  error={!!memoryValidation}
                  disabled={loading || saving}
                  value={execution.bufferMemoryMib}
                  min={minBufferMemoryMib}
                  max={maxBufferMemoryMib}
                  onChange={(bufferMemoryMib) => changeExecution({ bufferMemoryMib })}
                />
              </Grid>
            </Grid>
          </SettingsSection>
        )}
        <SettingsActions dirty={dirty} loading={loading} saving={saving} onCancel={cancel} />
      </Stack>
    </>
  );
};
