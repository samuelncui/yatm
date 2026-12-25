import Button, { buttonClasses, type ButtonProps } from "@mui/material/Button";
import { alpha, styled } from "@mui/material/styles";

const ChoiceButton = styled(Button)(({ theme }) => ({
  display: "flex",
  alignItems: "center",
  justifyContent: "flex-start",
  gap: "8px",
  width: "100%",
  minWidth: 0,
  padding: "8px 12px",
  borderColor: theme.palette.divider,
  backgroundColor: theme.palette.background.paper,
  color: theme.palette.text.primary,
  ...theme.typography.body2,
  textAlign: "left",
  "& > strong": { minWidth: 0, flex: "1 1 auto" },
  "& small": { ...theme.typography.caption, display: "block", color: theme.palette.text.secondary },
  "& > small": { flex: "0 0 auto" },
  "&:hover": { borderColor: theme.palette.divider, backgroundColor: theme.palette.grey[50] },
  '&[aria-pressed="true"]': {
    borderColor: theme.palette.primary.main,
    backgroundColor: alpha(theme.palette.primary.main, 0.08),
    "&:hover": { borderColor: theme.palette.primary.main },
  },
  [`&:focus-visible, &.${buttonClasses.focusVisible}`]: { outline: `2px solid ${theme.palette.primary.main}`, outlineOffset: "2px" },
  [`&.${buttonClasses.disabled}`]: {
    borderColor: theme.palette.divider,
    backgroundColor: theme.palette.action.disabledBackground,
    color: theme.palette.action.disabled,
    boxShadow: "none",
    "& small": { color: "inherit" },
  },
}));

/** Saved-version choices share presentation while callers own their content and selection. */
export const SavedVersionChoice = ({ selected, ...props }: Pick<ButtonProps, "children" | "disabled" | "onClick" | "aria-label"> & { selected: boolean }) => (
  <ChoiceButton {...props} type="button" variant="outlined" aria-pressed={selected} />
);
