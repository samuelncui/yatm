import { createTheme, type ThemeOptions } from "@mui/material/styles";
import { buttonClasses } from "@mui/material/Button";
import { chipClasses } from "@mui/material/Chip";
import { dialogTitleClasses } from "@mui/material/DialogTitle";
import { zhCN } from "@mui/material/locale";
import type {} from "@mui/x-date-pickers/themeAugmentation";
import type { Locale } from "@/i18n/locale";

// The sizes, colours and spacing here implement docs/architecture/visual-design.md. Style sheets read them
// through the --yatm-* variables the theme publishes.
const text = (fontSize: number, lineHeight: number, fontWeight = 400) => ({
  fontSize: `${fontSize}px`,
  lineHeight: `${lineHeight}px`,
  fontWeight,
  letterSpacing: 0,
});
const strong = 650;

const palette = {
  primary: { main: "#2563eb" },
  secondary: { main: "#14b8a6" },
  success: { main: "#15803d" },
  warning: { main: "#b77900" },
  error: { main: "#dc2626" },
  background: { default: "#f3f6fa", paper: "#ffffff" },
  grey: { 50: "#f8fafc", 100: "#eef2f7" },
  text: { primary: "#172033", secondary: "#667085", disabled: "#98a2b3" },
  divider: "#e1e7ef",
} satisfies ThemeOptions["palette"];

const typography = {
  fontFamily: 'Inter, ui-sans-serif, -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif',
  fontWeightMedium: strong,
  fontWeightBold: strong,
  h5: text(24, 32, strong),
  h6: text(18, 24, strong),
  subtitle1: text(16, 24, strong),
  subtitle2: text(14, 20, strong),
  body1: text(14, 20),
  body2: text(14, 20),
  button: { ...text(14, 20, strong), textTransform: "none" },
  caption: text(12, 16),
  overline: { ...text(12, 16, strong), textTransform: "none" },
} satisfies ThemeOptions["typography"];

const containerRadius = 12;
// A label in the frame of a field has the size of a caption, 12 of 14 px.
const frameLabelScale = 0.857;
const frameLegend = { "& legend": { fontSize: `${frameLabelScale}em` } };
// iOS zooms the page into a focused field whose text is smaller than 16 px.
const touchText = { "@media (pointer: coarse)": { fontSize: 16 } };

/** What the file browser takes over from the application; its own component styles stay its own. */
export const browserThemeOptions = { palette, typography };
export const browserTheme = {
  colors: { textActive: palette.primary.main },
  fontSizes: { rootPrimary: 14 },
  root: { borderRadius: containerRadius },
  toolbar: { fontSize: 14 },
};

const themeOptions = {
  cssVariables: { cssVarPrefix: "yatm" },
  palette,
  shape: { borderRadius: 8 },
  typography,
  components: {
    MuiCssBaseline: {
      styleOverrides: (theme) => ({
        a: {
          color: theme.vars!.palette.primary.main,
          textDecorationColor: `rgba(${theme.vars!.palette.primary.mainChannel} / 0.4)`,
          textUnderlineOffset: "3px",
          "&:hover": { textDecorationColor: "inherit" },
        },
        "code, pre": { fontFamily: "ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace" },
      }),
    },
    MuiButton: {
      defaultProps: { disableElevation: true },
      styleOverrides: {
        root: { minWidth: 0, padding: "8px 16px", variants: [{ props: { variant: "text" }, style: { padding: 8 } }] },
        // A small button differs in height only, so buttons of one row share their baseline.
        sizeSmall: { padding: "4px 8px", fontSize: typography.button.fontSize },
        outlined: { padding: "7px 15px" },
      },
    },
    MuiIconButton: { defaultProps: { size: "small" } },
    // The box of a checkbox, not its touch area, stands at the edge of the form.
    MuiFormControlLabel: { styleOverrides: { root: { marginLeft: -12 } } },
    MuiCheckbox: { defaultProps: { size: "small" } },
    MuiSwitch: { defaultProps: { size: "small" } },
    MuiTextField: { defaultProps: { size: "small" } },
    MuiFormControl: { defaultProps: { size: "small" } },
    MuiAutocomplete: { defaultProps: { size: "small" } },
    MuiInputBase: { styleOverrides: { root: touchText } },
    MuiInputLabel: {
      styleOverrides: {
        outlined: {
          variants: [
            {
              props: { shrink: true },
              // The smaller the label, the longer it may be before it ends with the field.
              style: { transform: `translate(14px, -8px) scale(${frameLabelScale})`, maxWidth: `calc(100% / ${frameLabelScale} - 32px)` },
            },
          ],
        },
      },
    },
    MuiOutlinedInput: { styleOverrides: { notchedOutline: frameLegend } },
    // The date field has components of its own, which take nothing from those of the other fields.
    MuiPickersTextField: { defaultProps: { size: "small" } },
    MuiPickersInputBase: { styleOverrides: { root: touchText } },
    MuiPickersOutlinedInput: { styleOverrides: { notchedOutline: frameLegend } },
    // A stack spaces its children with a gap, so a child keeps the margins it needs, such as a checkbox.
    MuiStack: { defaultProps: { useFlexGap: true } },
    MuiCard: {
      defaultProps: { variant: "outlined" },
      styleOverrides: { root: { borderRadius: containerRadius } },
    },
    MuiChip: {
      defaultProps: { size: "small" },
      styleOverrides: {
        root: {
          ...typography.caption,
          variants: (["primary", "success", "warning", "error"] as const).map((color) => ({
            props: { color, variant: "filled" as const },
            style: ({ theme }) => ({
              color: theme.vars!.palette[color].dark,
              backgroundColor: `rgba(${theme.vars!.palette[color].mainChannel} / 0.12)`,
              [`& .${chipClasses.deleteIcon}`]: { color: "inherit", opacity: 0.6, "&:hover": { color: "inherit", opacity: 1 } },
            }),
          })),
        },
      },
    },
    MuiDialog: {
      styleOverrides: {
        paper: { borderRadius: containerRadius, backgroundImage: "none" },
      },
    },
    MuiDialogTitle: { styleOverrides: { root: { padding: "16px 24px" } } },
    MuiDialogContent: {
      styleOverrides: {
        root: {
          padding: "8px 24px",
          display: "grid",
          gridTemplateColumns: "minmax(0, 1fr)",
          // A row keeps the height of its content; otherwise a card, which clips, would shrink before the dialog scrolls.
          gridAutoRows: "max-content",
          alignContent: "start",
          gap: 16,
          "& > p": { margin: 0 },
          // The space above keeps the label of a first field inside the scrolling area.
          variants: [{ props: { dividers: false }, style: { [`.${dialogTitleClasses.root} + &`]: { paddingTop: 8 } } }],
        },
        dividers: { padding: "16px 24px" },
      },
    },
    MuiDialogActions: {
      // A first text button moves left by its padding, as in an action row.
      styleOverrides: { root: { justifyContent: "flex-start", padding: "16px 24px", [`&:has(> .${buttonClasses.text}:not(* + *))`]: { paddingLeft: 16 } } },
    },
    MuiTab: { styleOverrides: { root: { ...typography.button } } },
    // Chinese headings otherwise break between any two characters in narrow columns.
    MuiTableCell: {
      styleOverrides: { head: ({ theme }) => ({ ...typography.overline, color: theme.vars!.palette.text.secondary, wordBreak: "keep-all" }) },
    },
    MuiTable: { defaultProps: { size: "small" } },
    MuiListItemText: { styleOverrides: { secondary: typography.caption } },
    MuiFormHelperText: { styleOverrides: { root: typography.caption } },
    MuiTooltip: { styleOverrides: { tooltip: typography.caption } },
    MuiLinearProgress: {
      styleOverrides: {
        root: ({ theme }) => ({ height: 4, borderRadius: 999, backgroundColor: theme.vars!.palette.grey[100] }),
        bar: { borderRadius: 999 },
      },
    },
  },
} satisfies ThemeOptions;

/** The public theme; MUI's own component texts follow the interface language. */
export const createAppTheme = (locale: Locale) => (locale === "zh-CN" ? createTheme(themeOptions, zhCN) : createTheme(themeOptions));

export const theme = createAppTheme("en");
