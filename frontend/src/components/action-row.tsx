import type { ReactNode } from "react";
import { buttonClasses } from "@mui/material/Button";
import Stack from "@mui/material/Stack";

/**
 * Inline actions stay together and scroll instead of shrinking on narrow screens. A row that starts
 * with a text button moves left by its padding, so the text stands under the content above.
 */
export const ActionRow = ({ children, className, "aria-label": ariaLabel }: { children: ReactNode; className?: string; "aria-label"?: string }) => (
  <Stack
    direction="row"
    className={className}
    aria-label={ariaLabel}
    sx={{
      minWidth: 0,
      maxWidth: "100%",
      justifyContent: "flex-start",
      alignItems: "center",
      gap: 1,
      overflowX: "auto",
      "& > *": { flexShrink: 0 },
      [`&:has(> .${buttonClasses.text}:not(* + *))`]: { ml: -1 },
    }}
  >
    {children}
  </Stack>
);
