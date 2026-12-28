import { i18n, type MessageDescriptor } from "@lingui/core";
import { msg } from "@lingui/core/macro";
import { memo } from "react";
import { Link } from "react-router";

import { styled } from "@mui/material/styles";
import ListItem, { type ListItemProps } from "@mui/material/ListItem";
import ListItemText from "@mui/material/ListItemText";
import Skeleton from "@mui/material/Skeleton";
import Typography from "@mui/material/Typography";

import { CopyStatus } from "@/entity";
import { formatFilesize, joinFacts } from "@/tools";

/** Room for a path and two lines about it, so that the reason of a failed file can be read in place. */
export const jobResultRowHeight = 72;
export const JobResultRow = styled(ListItem)<ListItemProps>(({ theme }) => ({
  boxSizing: "border-box",
  height: jobResultRowHeight,
  minHeight: jobResultRowHeight,
  padding: "0 24px",
  borderBottom: `1px solid ${theme.palette.divider}`,
}));
const ResultText = styled(ListItemText)({ padding: 0, margin: "4px 0" });
export const JobResultText = ({ primary, secondary }: { primary: string; secondary: string }) => (
  <ResultText
    primary={primary}
    secondary={secondary}
    slotProps={{
      primary: { noWrap: true, title: primary },
      secondary: {
        title: secondary,
        sx: { display: "-webkit-box", WebkitBoxOrient: "vertical", WebkitLineClamp: 2, overflow: "hidden", overflowWrap: "anywhere" },
      },
    }}
  />
);

const copyStatusLabels: Record<CopyStatus, MessageDescriptor> = {
  [CopyStatus.UNSPECIFIED]: msg({ message: "unspecified", context: "Copy status" }),
  [CopyStatus.PENDING]: msg({ message: "pending", context: "Copy status" }),
  [CopyStatus.STAGED]: msg({ message: "staged", context: "Copy status" }),
  [CopyStatus.SUBMITTED]: msg({ message: "submitted", context: "Copy status" }),
  [CopyStatus.COMPLETED]: msg({ message: "completed", context: "Copy status" }),
};

export const copyStatusLabel = (status: CopyStatus) => i18n._(copyStatusLabels[status]);

export interface FileState {
  path: string;
  status: CopyStatus;
  size: bigint;
  resultLabel?: string;
  resultMessage?: string;
  resultFileID?: bigint;
}

// The normal COMPLETED outcome adds nothing to the size, so only another state or a result is named.
export const FileRow = ({ src }: { src: FileState }) => (
  <JobResultRow component="div" disablePadding>
    <JobResultText
      primary={src.path}
      secondary={joinFacts([
        formatFilesize(src.size),
        src.resultLabel || (src.status !== CopyStatus.COMPLETED && copyStatusLabel(src.status)),
        src.resultMessage,
      ])}
    />
    {src.resultFileID ? (
      <Typography component={Link} to={`/file?file=${src.resultFileID}`} variant="body2" noWrap sx={{ ml: 2, flexShrink: 0 }}>
        View file
      </Typography>
    ) : null}
  </JobResultRow>
);

export const FileRowPlaceholder = memo(() => (
  <JobResultRow component="div" disablePadding aria-hidden>
    <Skeleton variant="text" width="80%" height={24} animation={false} />
  </JobResultRow>
));
