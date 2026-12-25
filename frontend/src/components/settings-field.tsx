import { ReactElement, ReactNode } from "react";
import Checkbox, { checkboxClasses } from "@mui/material/Checkbox";
import FormControl from "@mui/material/FormControl";
import FormControlLabel from "@mui/material/FormControlLabel";
import FormHelperText from "@mui/material/FormHelperText";
import TextField from "@mui/material/TextField";

/**
 * One settings control with the explanation that belongs to it: the label, the control and the
 * description travel together, so an explanation can never read as belonging to the next setting
 * or drift in spacing between screens.
 */
export const SettingsField = ({ label, control, description }: { label: string; control: ReactElement; description?: ReactNode }) => (
  <FormControl fullWidth>
    <FormControlLabel
      label={label}
      labelPlacement="start"
      control={control}
      // The box of a checkbox, not its touch area, ends at the edge of the form.
      sx={{ m: 0, justifyContent: "space-between", gap: 2, [`& .${checkboxClasses.root}`]: { mr: -1.5 } }}
    />
    {description && <FormHelperText sx={{ m: 0 }}>{description}</FormHelperText>}
  </FormControl>
);

// Where the label of a checkbox starts: its 38 px touch area less the 12 px it stands to the left.
const checkboxLabelStart = "26px";

/** A checkbox of a form with the explanation that belongs to it, under its label. */
export const CheckboxField = ({
  label,
  description,
  checked,
  disabled,
  onChange,
}: {
  label: string;
  description?: ReactNode;
  /** Undefined while the value is unknown. */
  checked: boolean | undefined;
  disabled?: boolean;
  onChange: (checked: boolean) => void;
}) => (
  <FormControl fullWidth>
    <FormControlLabel
      label={label}
      disabled={disabled}
      control={<Checkbox checked={checked ?? false} indeterminate={checked === undefined} onChange={(_, value) => onChange(value)} />}
    />
    {description && <FormHelperText sx={{ m: 0, pl: checkboxLabelStart }}>{description}</FormHelperText>}
  </FormControl>
);

/** A whole-number setting, bounded by the same limits the service validates. */
export const SettingsNumberField = ({
  label,
  value,
  min = 1,
  max,
  helperText,
  error,
  disabled,
  onChange,
}: {
  label: string;
  value: number;
  min?: number;
  max?: number;
  helperText?: ReactNode;
  error?: boolean;
  disabled?: boolean;
  onChange: (value: number) => void;
}) => (
  <TextField
    required
    fullWidth
    type="number"
    label={label}
    value={value || ""}
    helperText={helperText}
    error={error}
    disabled={disabled}
    slotProps={{ htmlInput: { min, max, step: 1 } }}
    onChange={(event) => onChange(Number(event.target.value))}
  />
);
