import { i18n } from "@lingui/core";
import { msg, t } from "@lingui/core/macro";
import type { MessageDescriptor } from "@lingui/core";
import { Fragment, useId, useRef, useState, type FormEvent } from "react";
import {
  Box,
  Button,
  Dialog,
  DialogActions,
  DialogContent,
  DialogContentText,
  DialogTitle,
  Table,
  TableBody,
  TableCell,
  TableContainer,
  TableHead,
  TableRow,
  TextField,
  Typography,
} from "@mui/material";

import { Feedback } from "@/components/feedback";
import { decimalBytes, megabytesPerSecond, seconds } from "@/components/job-calibration";
import { generationLabel } from "@/components/tape-density";
import { TapeReadParameters, type InspectDeviceResponse, type TapeDeviceReport } from "@/entity";
import { errorMessage } from "@/tools";

const maxDurationSeconds = 9223372036.854776;

type Section = "positioning" | "reading" | "completion" | "geometry";
// seconds: nonnegative duration; positiveSeconds: also above zero; rate: MB/s stored as bytes per
// second; megabytes: decimal MB stored as whole bytes; wraps: positive uint32.
type Kind = "seconds" | "positiveSeconds" | "rate" | "megabytes" | "wraps";
type Stored = number | bigint | undefined;

type ReadParameterField = {
  key: string;
  section: Section;
  field: string;
  kind: Kind;
  label: MessageDescriptor;
  helper: MessageDescriptor;
};

const readParameterGroups: { title: MessageDescriptor; fields: ReadParameterField[] }[] = [
  {
    title: msg`Positioning`,
    fields: [
      {
        key: "baseSeconds",
        section: "positioning",
        field: "baseSeconds",
        kind: "seconds",
        label: msg`Fixed positioning time (s)`,
        helper: msg`Fixed time of every LOCATE the drive does not stream through.`,
      },
      {
        key: "seekSecondsPerWrap",
        section: "positioning",
        field: "seekSecondsPerWrap",
        kind: "seconds",
        label: msg`Seek time for one complete span (s)`,
        helper: msg`Time to move one complete longitudinal tape span at seek speed, not the time to read a wrap.`,
      },
      {
        key: "approachReversalSeconds",
        section: "positioning",
        field: "approachReversalSeconds",
        kind: "seconds",
        label: msg`Added time when arriving against the wrap direction (s)`,
        helper: msg`Also added once for each wrap turn crossed while reading.`,
      },
      {
        key: "streamingBytes",
        section: "positioning",
        field: "streamingBytes",
        kind: "megabytes",
        label: msg`Streaming distance (MB)`,
        helper: msg`How far ahead the drive reaches by continuing to read instead of positioning. Empty or 0 never applies.`,
      },
    ],
  },
  {
    title: msg`Reading`,
    fields: [
      {
        key: "bytesPerSecond",
        section: "reading",
        field: "bytesPerSecond",
        kind: "rate",
        label: msg`Read rate (MB/s)`,
        helper: msg`Reading speed in decimal megabytes per second; it also prices a read-speed locate.`,
      },
      {
        key: "filemarkOverheadSeconds",
        section: "reading",
        field: "filemarkOverheadSeconds",
        kind: "seconds",
        label: msg`Filemark overhead (s)`,
        helper: msg`Added for each crossed filemark and the following READ. Empty leaves it unpriced.`,
      },
    ],
  },
  {
    title: msg`Rewind and unload`,
    fields: [
      {
        key: "fixedSeconds",
        section: "completion",
        field: "fixedSeconds",
        kind: "seconds",
        label: msg`Fixed time (s)`,
        helper: msg`Fixed part of the normal rewind and unload.`,
      },
      {
        key: "fullSpanSeconds",
        section: "completion",
        field: "fullSpanSeconds",
        kind: "positiveSeconds",
        label: msg`Full-span time (s)`,
        helper: msg`Rewind and unload time across one physical tape length; must be above 0.`,
      },
      {
        key: "ltfsUnmountSeconds",
        section: "completion",
        field: "ltfsUnmountSeconds",
        kind: "seconds",
        label: msg`LTFS unmount time (s)`,
        helper: msg`Added for the LTFS unmount script and finalization; tar ignores it.`,
      },
    ],
  },
  {
    title: msg`Geometry`,
    fields: [
      {
        key: "nominalWraps",
        section: "geometry",
        field: "nominalWraps",
        kind: "wraps",
        label: msg`Nominal wraps`,
        helper: msg`Whole number of wraps on the cartridge; required to derive geometry from a live wrap report.`,
      },
    ],
  },
];

const readParameterFields = readParameterGroups.flatMap((group) => group.fields);

const storedValue = (value: TapeReadParameters, field: ReadParameterField): Stored =>
  (value[field.section] as Record<string, Stored> | undefined)?.[field.field];

// shiftDecimal moves the decimal point of a nonnegative decimal text six places right, exactly.
const shiftDecimal = (text: string): { whole: bigint; fraction: string } | undefined => {
  const match = /^(\d*)(?:\.(\d*))?$/.exec(text);
  if (!match || !(match[1] || match[2])) return undefined;
  const digits = (match[2] ?? "").padEnd(6, "0");
  return { whole: BigInt((match[1] || "0") + digits.slice(0, 6)), fraction: digits.slice(6).replace(/0+$/, "") };
};

const formatText = (field: ReadParameterField, value: Stored): string => {
  if (value === undefined) return "";
  if (field.kind === "megabytes") {
    const bytes = value as bigint;
    const fraction = (bytes % 1000000n).toString().padStart(6, "0").replace(/0+$/, "");
    return `${bytes / 1000000n}${fraction ? `.${fraction}` : ""}`;
  }
  if (field.kind === "rate") return String((value as number) / 1e6);
  return String(value);
};

// parseText converts one field's text to its stored value, or names why it is not usable.
const parseText = (field: ReadParameterField, input: string): { value?: Stored; error?: string } => {
  const text = input.trim();
  if (!text) return { value: undefined };
  if (field.kind === "megabytes" || field.kind === "rate") {
    const shifted = shiftDecimal(text);
    if (!shifted) return { error: t`Enter a nonnegative decimal number.` };
    if (field.kind === "rate") {
      const rate = Number(`${shifted.whole}${shifted.fraction ? `.${shifted.fraction}` : ""}`);
      return Number.isFinite(rate) && rate > 0 ? { value: rate } : { error: t`Must be finite and above 0.` };
    }
    if (shifted.fraction) return { error: t`Use at most six decimal places (whole bytes).` };
    return shifted.whole <= 0xffffffffffffffffn ? { value: shifted.whole } : { error: t`Must be at most 18446744073709.551615 MB.` };
  }
  const number = Number(text);
  if (field.kind === "wraps")
    return Number.isInteger(number) && number > 0 && number <= 0xffffffff ? { value: number } : { error: t`Must be a whole number between 1 and 4294967295.` };
  if (!Number.isFinite(number) || Math.abs(number) >= maxDurationSeconds) return { error: t`Must be a finite number of seconds below 9223372036.` };
  if (number < 0) return { error: t`Must be nonnegative.` };
  if (field.kind === "positiveSeconds" && number <= 0) return { error: t`Must be above 0.` };
  return { value: number };
};

/** The editable text of one generation's read parameters, by field. */
type ReadParametersForm = Record<string, string>;

export const readParametersForm = (value: TapeReadParameters): ReadParametersForm =>
  Object.fromEntries(readParameterFields.map((field) => [field.key, formatText(field, storedValue(value, field))]));

/** Inline field errors, keyed like the form. */
export const readParametersFormErrors = (form: ReadParametersForm): Record<string, string> => {
  const errors: Record<string, string> = {};
  for (const field of readParameterFields) {
    const { error } = parseText(field, form[field.key]);
    if (error) errors[field.key] = error;
  }
  return errors;
};

// compact drops a sub-message whose fields are all absent and that carries nothing else.
const compact = <T extends object>(value: T): T | undefined =>
  Object.values(value).some((entry) => entry !== undefined) ||
  Object.getOwnPropertySymbols(value).some((key) => Object.prototype.propertyIsEnumerable.call(value, key))
    ? value
    : undefined;

/**
 * Applies the form to the values it started from. A field whose text is unchanged keeps its stored value
 * exactly, and what the form does not show, including unknown fields, is carried over. Edited values no
 * longer come from the source they name, so an edit clears the source reference.
 */
export const applyReadParametersForm = (original: TapeReadParameters, form: ReadParametersForm): TapeReadParameters => {
  const initial = readParametersForm(original);
  const changed = readParameterFields.filter((field) => form[field.key] !== initial[field.key]);
  if (!changed.length) return original;
  const sections: Record<Section, Record<string, Stored>> = {
    positioning: { ...original.positioning },
    reading: { ...original.reading },
    completion: { ...original.completion },
    geometry: { ...original.geometry },
  };
  for (const field of changed) sections[field.section][field.field] = parseText(field, form[field.key]).value;
  return {
    ...original,
    positioning: compact(sections.positioning) as TapeReadParameters["positioning"],
    reading: compact(sections.reading) as TapeReadParameters["reading"],
    completion: compact(sections.completion) as TapeReadParameters["completion"],
    geometry: compact(sections.geometry) as TapeReadParameters["geometry"],
    sourceReference: "",
  };
};

const ofDensity = (values: TapeReadParameters[], code?: number) => values.find((entry) => entry.appliesTo?.densityCode === code);
// A density the server has no built-in values for starts with every value unknown.
const builtinOf = (builtin: TapeReadParameters[], code?: number) => ofDensity(builtin, code) ?? TapeReadParameters.create({ appliesTo: { densityCode: code } });

/**
 * The values of every LTO generation the drive reads, or of every known one while the drive has not reported
 * them, beside the generations the device has values of its own for.
 */
export const readParameterRows = (value: TapeReadParameters[], builtin: TapeReadParameters[], tape?: TapeDeviceReport): TapeReadParameters[] => {
  const densities = (values: TapeReadParameters[]) => values.flatMap((entry) => entry.appliesTo?.densityCode ?? []);
  const codes = new Set([...(tape?.supportedDensityCodes.length ? tape.supportedDensityCodes : densities(builtin)), ...densities(value)]);
  if (tape?.densityCode !== undefined) codes.add(tape.densityCode);
  return [...codes].sort((left, right) => left - right).map((code) => ofDensity(value, code) ?? builtinOf(builtin, code));
};

/** Replaces the device's values of one generation. Values equal to the built-in ones are not stored, so they follow the product. */
export const withReadParameters = (value: TapeReadParameters[], builtin: TapeReadParameters[], next: TapeReadParameters): TapeReadParameters[] => {
  const code = next.appliesTo?.densityCode;
  if (TapeReadParameters.equals({ ...builtinOf(builtin, code), sourceReference: "" }, { ...next, sourceReference: "" }))
    return value.filter((entry) => entry.appliesTo?.densityCode !== code);
  return ofDensity(value, code) ? value.map((entry) => (entry.appliesTo?.densityCode === code ? next : entry)) : [...value, next];
};

const valueCell = { whiteSpace: "nowrap" };
// Edit stays in view where a narrow window scrolls the values.
const editCell = { position: "sticky", right: 0, bgcolor: "background.paper", whiteSpace: "nowrap" };

/** One device's read parameters: one row for each LTO generation, all edited in the same dialog. */
export const ReadParametersTable = ({
  value,
  builtin,
  report,
  disabled,
  onSave,
}: {
  value: TapeReadParameters[];
  /** The server's built-in values of every generation it knows. */
  builtin: TapeReadParameters[];
  report: InspectDeviceResponse | null;
  disabled: boolean;
  /** Stores the values of one generation; a rejection stays in the dialog. */
  onSave: (value: TapeReadParameters) => Promise<void>;
}) => {
  const [editing, setEditing] = useState<TapeReadParameters>();
  const tape = report?.report.oneofKind === "tape" ? report.report.tape : undefined;
  return (
    <>
      <Typography variant="body2" color="textSecondary">
        {tape?.supportedDensityCodes.length
          ? t`A read uses the values for the generation of the loaded cartridge.`
          : t`A read uses the values for the generation of the loaded cartridge. The drive has not reported which generations it reads, so all of them are listed.`}
      </Typography>
      <TableContainer>
        <Table aria-label={t`Read parameters`}>
          <TableHead>
            <TableRow>
              <TableCell>{t`LTO generation`}</TableCell>
              <TableCell align="right">{t`Fixed positioning time`}</TableCell>
              <TableCell align="right">{t`Seek time for one span`}</TableCell>
              <TableCell align="right">{t`Added time when arriving against the wrap direction`}</TableCell>
              <TableCell align="right">{t`Streaming distance`}</TableCell>
              <TableCell align="right">{t`Read rate`}</TableCell>
              <TableCell sx={editCell} />
            </TableRow>
          </TableHead>
          <TableBody>
            {readParameterRows(value, builtin, tape).map((parameters) => {
              const label = generationLabel(parameters.appliesTo?.densityCode);
              return (
                <TableRow key={parameters.appliesTo?.densityCode}>
                  <TableCell component="th" scope="row" sx={valueCell}>
                    {label}
                  </TableCell>
                  <TableCell align="right" sx={valueCell}>
                    {seconds(parameters.positioning?.baseSeconds)}
                  </TableCell>
                  <TableCell align="right" sx={valueCell}>
                    {seconds(parameters.positioning?.seekSecondsPerWrap)}
                  </TableCell>
                  <TableCell align="right" sx={valueCell}>
                    {seconds(parameters.positioning?.approachReversalSeconds)}
                  </TableCell>
                  <TableCell align="right" sx={valueCell}>
                    {decimalBytes(parameters.positioning?.streamingBytes)}
                  </TableCell>
                  <TableCell align="right" sx={valueCell}>
                    {megabytesPerSecond(parameters.reading?.bytesPerSecond)}
                  </TableCell>
                  <TableCell align="right" padding="none" sx={editCell}>
                    <Button
                      type="button"
                      size="small"
                      disabled={disabled}
                      aria-label={t`Edit read parameters for ${label}`}
                      onClick={() => setEditing(parameters)}
                    >
                      {t`Edit`}
                    </Button>
                  </TableCell>
                </TableRow>
              );
            })}
          </TableBody>
        </Table>
      </TableContainer>
      {editing && (
        <ReadParametersDialog
          value={editing}
          builtin={builtinOf(builtin, editing.appliesTo?.densityCode)}
          onSave={onSave}
          onClose={() => setEditing(undefined)}
        />
      )}
    </>
  );
};

/** Edits every value of one generation. Save stores them at once, apart from the edits of the page. */
const ReadParametersDialog = ({
  value,
  builtin,
  onSave,
  onClose,
}: {
  value: TapeReadParameters;
  builtin: TapeReadParameters;
  onSave: (value: TapeReadParameters) => Promise<void>;
  onClose: () => void;
}) => {
  const titleID = useId();
  // The values the text started from: those of the row, or the built-in ones after a reset.
  const [original, setOriginal] = useState(value);
  const [form, setForm] = useState(() => readParametersForm(value));
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const submitting = useRef(false);
  const label = generationLabel(value.appliesTo?.densityCode);
  const errors = readParametersFormErrors(form);
  const invalid = Object.keys(errors).length > 0;

  const close = () => {
    if (!submitting.current) onClose();
  };
  const submit = async () => {
    if (submitting.current || invalid) return;
    submitting.current = true;
    setBusy(true);
    setError("");
    try {
      const next = applyReadParametersForm(original, form);
      if (next !== value) await onSave(next);
      onClose();
    } catch (reason) {
      setError(errorMessage(reason, t`Could not save the read parameters`));
    } finally {
      submitting.current = false;
      setBusy(false);
    }
  };

  return (
    <Dialog
      open
      onClose={close}
      aria-labelledby={titleID}
      maxWidth="md"
      fullWidth
      slotProps={{
        paper: {
          component: "form",
          onSubmit: (event: FormEvent) => {
            // The dialog renders inside the Device settings form; its submission does not save that page.
            event.preventDefault();
            event.stopPropagation();
            void submit();
          },
        },
      }}
    >
      <DialogTitle id={titleID}>{t`Read parameters for ${label}`}</DialogTitle>
      <DialogContent>
        <DialogContentText variant="body2">
          {t`An empty value is unknown, and a read that needs it keeps logical order. Do not enter 0 for a value that you have not measured.`}
        </DialogContentText>
        <Box sx={{ display: "grid", gridTemplateColumns: { xs: "minmax(0, 1fr)", sm: "repeat(2, minmax(0, 1fr))" }, gap: 2 }}>
          {readParameterGroups.map((group) => (
            <Fragment key={group.title.id}>
              <Typography variant="subtitle2" component="h3" sx={{ gridColumn: "1 / -1" }}>
                {i18n._(group.title)}
              </Typography>
              {group.fields.map((field) => (
                <TextField
                  key={field.key}
                  fullWidth
                  label={i18n._(field.label)}
                  value={form[field.key]}
                  disabled={busy}
                  placeholder={t`Unknown`}
                  slotProps={{ htmlInput: { inputMode: "decimal" }, inputLabel: { shrink: true } }}
                  error={!!errors[field.key]}
                  helperText={errors[field.key] || i18n._(field.helper)}
                  onChange={(event) => setForm({ ...form, [field.key]: event.target.value })}
                />
              ))}
            </Fragment>
          ))}
        </Box>
        {error && <Feedback severity="error">{error}</Feedback>}
      </DialogContent>
      <DialogActions>
        <Button type="submit" variant="contained" disabled={busy || invalid}>
          {busy ? t`Saving…` : t`Save`}
        </Button>
        <Button type="button" disabled={busy} onClick={close}>
          {t`Cancel`}
        </Button>
        <Button
          type="button"
          disabled={busy}
          onClick={() => {
            setOriginal(builtin);
            setForm(readParametersForm(builtin));
          }}
        >
          {t`Reset to built-in`}
        </Button>
      </DialogActions>
    </Dialog>
  );
};
