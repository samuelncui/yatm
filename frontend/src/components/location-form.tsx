import { t } from "@lingui/core/macro";
import { Feedback } from "@/components/feedback";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { Button, Checkbox, Grid, Stack, TextField } from "@mui/material";
import { locationCli } from "@/api";
import { Location } from "@/entity";
import { SettingsField } from "@/components/settings-field";
import { SettingsSection, UnsavedChangesPrompt } from "@/components/settings-page";
import { LocationPathPicker } from "@/components/location-path-picker";
import { ActionRow } from "@/components/action-row";
import { errorMessage } from "@/tools";

export const LocationForm = ({
  source,
  onSaved,
  onCancel,
  onDirtyChange,
  additionalActions,
}: {
  source?: Location;
  onSaved: (location: Location) => void;
  onCancel: () => void;
  onDirtyChange?: (dirty: boolean) => void;
  additionalActions?: (busy: boolean) => { beforeCancel: ReactNode; afterCancel: ReactNode };
}) => {
  const initial = {
    name: source?.name ?? "",
    rootPath: source?.rootPath ?? "",
    ignore: source?.config?.ignore?.text ?? "",
    restoreTarget: source?.restoreTarget ?? false,
    useMmap: source?.config?.useMmap ?? false,
  };
  const [value, setValue] = useState(initial);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [browsing, setBrowsing] = useState(false);
  const leave = useRef(false);
  const dirty = JSON.stringify(value) !== JSON.stringify(initial);
  useEffect(() => {
    onDirtyChange?.(dirty);
    return () => onDirtyChange?.(false);
  }, [dirty, onDirtyChange]);
  const save = async () => {
    if (busy) return;
    setBusy(true);
    setError("");
    try {
      const location = Location.create({
        ...source,
        name: value.name,
        rootPath: value.rootPath,
        restoreTarget: value.restoreTarget,
        config: { ignore: { format: "gitignore", text: value.ignore }, useMmap: value.useMmap },
      });
      const reply = await (source ? locationCli.update({ location }) : locationCli.create({ location })).response;
      if (!reply.location) throw new Error("Location reply is missing");
      leave.current = true;
      onSaved(reply.location);
    } catch (error) {
      setError(errorMessage(error, t`Could not save location`));
    } finally {
      setBusy(false);
    }
  };
  const cancel = () => {
    leave.current = true;
    onCancel();
  };
  const actions = additionalActions?.(busy);
  return (
    <>
      <Stack
        component="form"
        noValidate
        spacing={2}
        onSubmit={(event) => {
          event.preventDefault();
          void save();
        }}
      >
        <SettingsSection title={t`Location`}>
          <Grid container spacing={2}>
            <Grid size={{ xs: 12, lg: 4 }}>
              <TextField
                required
                fullWidth
                disabled={busy}
                label={t`Name`}
                value={value.name}
                onChange={(event) => setValue({ ...value, name: event.target.value })}
              />
            </Grid>
            <Grid size={{ xs: 12, lg: 8 }}>
              <Stack direction={{ xs: "column", sm: "row" }} sx={{ alignItems: { xs: "stretch", sm: "flex-start" }, gap: 1 }}>
                <TextField
                  required
                  fullWidth
                  disabled={busy}
                  label={t`Directory`}
                  value={value.rootPath}
                  onChange={(event) => setValue({ ...value, rootPath: event.target.value })}
                />
                <Button disabled={busy} onClick={() => setBrowsing(true)} sx={{ flexShrink: 0, alignSelf: "flex-start" }}>
                  {t`Browse directories`}
                </Button>
              </Stack>
            </Grid>
            <Grid size={12}>
              <SettingsField
                label={t`Preferred restore destination`}
                control={<Checkbox disabled={busy} checked={value.restoreTarget} onChange={(_, restoreTarget) => setValue({ ...value, restoreTarget })} />}
              />
            </Grid>
            <Grid size={12}>
              <TextField
                fullWidth
                disabled={busy}
                label={t`Ignore`}
                multiline
                minRows={5}
                value={value.ignore}
                onChange={(event) => setValue({ ...value, ignore: event.target.value })}
                placeholder={"# Gitignore rules\n*.tmp\ndownloads/"}
                slotProps={{ htmlInput: { style: { fontFamily: "ui-monospace, monospace" } } }}
                helperText={
                  <>
                    {source
                      ? t`Gitignore syntax; folder .gitignore files are not loaded.`
                      : t`Gitignore syntax; folder .gitignore files are not loaded. Leave blank to use the server's default rules. Custom text replaces those defaults.`}
                  </>
                }
              />
            </Grid>
          </Grid>
        </SettingsSection>
        <SettingsSection title={t`Advanced`} description={value.useMmap ? t`Use mmap for content reads` : undefined} collapsible>
          <SettingsField
            label={t`Use mmap for content reads`}
            description={t`Use memory mapping when Archive and Scan read original file content. Off by default.`}
            control={<Checkbox disabled={busy} checked={value.useMmap} onChange={(_, useMmap) => setValue({ ...value, useMmap })} />}
          />
        </SettingsSection>
        {error && <Feedback severity="error">{error}</Feedback>}
        <ActionRow>
          <Button type="submit" variant="contained" disabled={busy || !value.name.trim() || !value.rootPath.trim() || (!!source && !dirty)}>
            {busy ? t`Saving…` : source ? t`Save changes` : t`Add location`}
          </Button>
          {actions?.beforeCancel}
          <Button disabled={busy} onClick={cancel}>
            {t`Cancel`}
          </Button>
          {actions?.afterCancel}
        </ActionRow>
      </Stack>
      {browsing && (
        <LocationPathPicker
          initialPath={value.rootPath}
          onClose={() => setBrowsing(false)}
          onChoose={(rootPath) => {
            setValue((current) => ({ ...current, rootPath }));
            setBrowsing(false);
          }}
        />
      )}
      <UnsavedChangesPrompt when={() => dirty && !leave.current}>{t`Your Location configuration has not been saved.`}</UnsavedChangesPrompt>
    </>
  );
};
