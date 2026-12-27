import { t } from "@lingui/core/macro";
import { useState } from "react";
import { Button, Stack, TextField } from "@mui/material";
import { ActionRow } from "@/components/action-row";
import { useSettingsEditor } from "@/components/settings-editor";
import { SettingsActions, SettingsEditorFeedback, SettingsSection } from "@/components/settings-page";
import { CompressionSettings, ExtensionList, SettingsGroup } from "@/entity";

const maxExtensionBytes = 255;
const separators = /[\s,]+/;

/** Splits typed text into extensions; commas and whitespace separate them. */
export const parseExtensions = (text: string): string[] => text.split(separators).filter((extension) => extension !== "");

/** The error of a typed extension list, or an empty string when the service would accept it. */
export const extensionsError = (extensions: string[]): string => {
  const seen = new Set<string>();
  for (const extension of extensions) {
    if (/[./\0]/.test(extension) || new TextEncoder().encode(extension).length > maxExtensionBytes) {
      return t`An extension is written without a dot or slash and is at most 255 bytes.`;
    }
    const key = extension.toLowerCase();
    if (seen.has(key)) return t`An extension appears twice in this list.`;
    seen.add(key);
  }
  return "";
};

/**
 * One extension list as typed text. An absent list shows the built-in value; typing sets the list and
 * Reset to built-in makes it absent again.
 */
const ExtensionListField = ({
  label,
  helper,
  value,
  builtin,
  disabled,
  onChange,
}: {
  label: string;
  helper?: string;
  value: ExtensionList | undefined;
  builtin: string[];
  disabled: boolean;
  onChange: (value: ExtensionList | undefined) => void;
}) => {
  const effective = value ? value.extensions : builtin;
  const [text, setText] = useState(() => effective.join(", "));
  // A list that arrives from outside, such as a reset or a cancel, replaces the text; the text's own edits do not.
  const [shown, setShown] = useState(value);
  let current = text;
  if (shown !== value) {
    setShown(value);
    if (parseExtensions(text).join("\0") !== effective.join("\0")) {
      current = effective.join(", ");
      setText(current);
    }
  }
  const error = extensionsError(parseExtensions(current));
  return (
    <Stack spacing={1}>
      <TextField
        fullWidth
        multiline
        minRows={3}
        label={label}
        value={current}
        disabled={disabled}
        error={!!error}
        helperText={error || [!value && builtin.length ? t`Built-in list.` : "", helper].filter(Boolean).join(" ")}
        slotProps={{ inputLabel: { shrink: true } }}
        onChange={(event) => {
          setText(event.target.value);
          onChange(ExtensionList.create({ extensions: parseExtensions(event.target.value) }));
        }}
      />
      <ActionRow>
        <Button type="button" size="small" disabled={disabled || !value} aria-label={t`Reset ${label} to built-in`} onClick={() => onChange(undefined)}>
          {t`Reset to built-in`}
        </Button>
      </ActionRow>
    </Stack>
  );
};

/** The file types Compression leaves as is, for every write. */
export const CompressionSettingsBrowser = () => {
  const editor = useSettingsEditor(SettingsGroup.COMPRESSION, CompressionSettings);
  const { cancel, dirty, draft, error, invalid, loading, reload, save, saved, saving, setDraft, reject } = editor;
  const disabled = loading || saving;
  const hasError = !!draft && [draft.excludedExtensions, draft.onlyExtensions].some((list) => !!list && !!extensionsError(list.extensions));
  const change = (field: "excludedExtensions" | "onlyExtensions", list: ExtensionList | undefined) =>
    setDraft((value) => (value ? { ...value, [field]: list } : value));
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
          if (hasError) reject("");
          else void save();
        }}
      >
        {draft && (
          <SettingsSection
            title={t`Extensions`}
            description={t`Write extensions without a dot, separated by commas or spaces. A file’s last extension is compared case-insensitively. An extension in both lists is excluded. Files below 4 KiB are written as is.`}
          >
            <ExtensionListField
              label={t`Excluded extensions`}
              value={draft.excludedExtensions}
              builtin={draft.builtinExcludedExtensions}
              disabled={disabled}
              onChange={(list) => change("excludedExtensions", list)}
            />
            <ExtensionListField
              label={t`Only-compress extensions`}
              helper={t`When not empty, only files with these extensions are compressed. An empty list allows every extension.`}
              value={draft.onlyExtensions}
              builtin={[]}
              disabled={disabled}
              onChange={(list) => change("onlyExtensions", list)}
            />
          </SettingsSection>
        )}
        <SettingsActions dirty={dirty} loading={loading} saving={saving} onCancel={cancel} />
      </Stack>
    </>
  );
};
