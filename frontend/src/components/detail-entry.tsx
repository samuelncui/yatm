import { type ReactNode } from "react";
import { Accordion, AccordionDetails, AccordionSummary, accordionClasses, accordionDetailsClasses, accordionSummaryClasses, styled } from "@mui/material";
import ExpandMoreRoundedIcon from "@mui/icons-material/ExpandMoreRounded";

const EntryCard = styled(Accordion)(({ theme }) => ({
  margin: 0,
  background: theme.palette.background.paper,
  border: `1px solid ${theme.palette.divider}`,
  borderRadius: 8,
  boxShadow: "none",
  [`&.${accordionClasses.expanded}`]: { margin: 0 },
  "&:before": { display: "none" },
  [`& .${accordionSummaryClasses.root}`]: { minHeight: 0, padding: 12 },
  [`& .${accordionSummaryClasses.content}, & .${accordionSummaryClasses.content}.${accordionSummaryClasses.expanded}`]: { margin: 0 },
  [`& .${accordionSummaryClasses.expandIconWrapper}`]: { color: theme.palette.text.secondary, alignSelf: "flex-start", marginTop: 0 },
  [`& .${accordionDetailsClasses.root}`]: { display: "grid", gap: 12, justifyItems: "start", padding: 12, borderTop: `1px solid ${theme.palette.divider}` },
}));

/** One entry of a list in a detail panel: what it is with one line about it, and its facts once it is opened. */
export const DetailEntry = ({ id, icon, title, note, children }: { id: string; icon: ReactNode; title: string; note: string; children: ReactNode }) => (
  <EntryCard className="copy-card" disableGutters elevation={0}>
    <AccordionSummary expandIcon={<ExpandMoreRoundedIcon />} aria-controls={`${id}-details`} id={`${id}-summary`}>
      <span className="copy-heading">
        {icon}
        <span className="copy-heading-text">
          <strong>{title}</strong>
          <small>{note}</small>
        </span>
      </span>
    </AccordionSummary>
    <AccordionDetails>{children}</AccordionDetails>
  </EntryCard>
);
