import { t } from "@lingui/core/macro";
import { Feedback } from "@/components/feedback";
import { useCallback, useRef, useState } from "react";

import Alert from "@mui/material/Alert";
import CircularProgress from "@mui/material/CircularProgress";
import Stack from "@mui/material/Stack";
import { contentTime } from "@/components/content-status";

import { mediaCli, volumeSpaceLabel } from "@/api";
import { mediaKindLabel } from "@/media-kind";
import { MediaKind } from "@/entity";
import type { InspectMediaResponse } from "@/entity";
import { formatFilesize, errorMessage } from "@/tools";

export const useMediaInspect = () => {
  const [reply, setReply] = useState<InspectMediaResponse | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");
  const sequence = useRef(0);

  const inspect = useCallback(async (kind: MediaKind, device: string, identity?: string) => {
    const current = ++sequence.current;
    setLoading(true);
    setError("");
    try {
      const value = await mediaCli.inspect({ kind, device, identity: identity || undefined }).response;
      if (current !== sequence.current) return null;
      setReply(value);
      return value;
    } catch (reason) {
      if (current !== sequence.current) return null;
      setReply(null);
      setError(errorMessage(reason, t`Unable to inspect Media`));
      return null;
    } finally {
      if (current === sequence.current) setLoading(false);
    }
  }, []);

  const reset = useCallback(() => {
    sequence.current += 1;
    setReply(null);
    setLoading(false);
    setError("");
  }, []);

  return { reply, loading, error, inspect, reset };
};

export const MediaInspectResult = ({ reply, loading, error }: { reply: InspectMediaResponse | null; loading: boolean; error?: string }) => {
  if (loading) {
    return (
      <Stack direction="row" spacing={1} sx={{ mt: 2, alignItems: "center" }}>
        <CircularProgress size={18} />
        <span>{t`Inspecting Media…`}</span>
      </Stack>
    );
  }
  if (error) return <Feedback severity="error">{error}</Feedback>;
  if (!reply) return null;

  const media = reply.media;
  const kind = media ? mediaKindLabel(media.kind) : t`Media`;
  const name = media?.name || t`Unnamed`;
  const fileCount = media ? reply.fileCount.toString() : "";
  const written = media ? formatFilesize(media.writtenBytes) : "";
  const created = media ? contentTime(media.createdAtNs) : "";
  const lastWritten = reply.lastWrittenAtNs !== undefined ? contentTime(reply.lastWrittenAtNs) : "";
  const space = media?.kind === MediaKind.VOLUME ? volumeSpaceLabel(media) : "";
  const profile = reply.profile;
  const disc = profile?.kind.oneofKind === "disc";
  const volume = profile?.kind.oneofKind === "volume";
  const filesystemLabel = profile?.label || t`None`;
  const profileType = profile?.type ?? "";
  const serialNumber = profile?.serialNumber ?? "";
  const scriptGroup = reply.recommendedScriptGroup;
  return (
    <Stack spacing={0.5} sx={{ mt: 2, overflowWrap: "anywhere" }}>
      <strong>{reply.identity || t`No Media identity detected`}</strong>
      {(disc || profile?.label) && <span>{t`Filesystem label: ${filesystemLabel}`}</span>}
      {profileType && <span>{t`Type: ${profileType}`}</span>}
      {serialNumber && <span>{t`Serial number: ${serialNumber}`}</span>}
      {volume && <span>{scriptGroup ? t`Recommended Script group: ${scriptGroup}` : t`No Script group is recommended for this type.`}</span>}
      {media ? (
        <>
          <span>{t`${kind}: ${name}`}</span>
          <span>{t`${fileCount} files · ${written} written`}</span>
          <span>{t`Created ${created}`}</span>
          {reply.lastWrittenAtNs !== undefined && <span>{t`Last written ${lastWritten}`}</span>}
          {media.kind === MediaKind.VOLUME && <span>{space}</span>}
        </>
      ) : (
        <Alert severity="info">{t`This Media is not registered in the Library.`}</Alert>
      )}
    </Stack>
  );
};
