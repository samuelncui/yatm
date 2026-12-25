import type { ReactNode } from "react";
import Box from "@mui/material/Box";
import Stack from "@mui/material/Stack";
import { PageHeading } from "@/components/page-heading";

/**
 * A page that reads from top to bottom: its margins, its heading and one gap between its blocks.
 * `fill` gives the blocks the height of the window, for a page whose last block scrolls by itself.
 */
export const Page = ({
  title,
  description,
  actions,
  fill = false,
  children,
}: {
  title: string;
  description?: ReactNode;
  actions?: ReactNode;
  fill?: boolean;
  children?: ReactNode;
}) => (
  // The page scrolls outside the stack, so its blocks keep their full height.
  <Box sx={{ width: "100%", height: "100%", p: { xs: 1.5, md: 3 }, boxSizing: "border-box", overflowY: fill ? "hidden" : "auto", textAlign: "left" }}>
    <Stack spacing={2} sx={fill ? { height: "100%", minHeight: 0 } : undefined}>
      <PageHeading title={title} description={description} actions={actions} />
      {children}
    </Stack>
  </Box>
);
