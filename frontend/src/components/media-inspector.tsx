import { t } from "@lingui/core/macro";
import { useEffect, useState } from "react";
import { Alert, Button } from "@mui/material";
import { Link } from "react-router";
import { tapeFormatLabel, tapeFormatName, tapeTarOf } from "@/components/tape-format";
import StorageRoundedIcon from "@mui/icons-material/StorageRounded";
import { MediaKind, PositionHealth, TapeRecordMode, type Media, type Position } from "@/entity";
import { ContentCopies, ContentPreview, copyHealthLabel, sizeOnMedia } from "@/components/file-content";
import { archiveColors, contentHex, contentMode, contentTime } from "@/components/content-status";
import { accessLabel, isArchivePosition, mediaCli, isMediaFile, type MediaFileData, type MediaPositionFileData } from "@/api";
import { mediaKindLabel } from "@/media-kind";
import { formatFilesize, joinFacts } from "@/tools";
import { ActionRow } from "./action-row";
import { DetailSurface } from "./detail-surface";
import { Feedback } from "./feedback";
import { TapeWrites } from "./tape-writes";
import { memberStates, parityOnMedia, unhealthyParityShards, useSeries } from "./media-series";
import { ResolveDifferencesDialog, pendingHealth } from "./resolve-differences-dialog";

/**
 * The Media page's panel: it details whichever row the browser selected - a Media, or one Position
 * on it - from facts the row already carries; selecting a Volume only probes for pending differences, and a Media series
 * member reads its series once for the series' name and its own parity on Media. A Position also shows
 * the Archived copies of its content and, when it records a Signature, that content's Preview.
 */
export const MediaInspector = ({
  selection,
  media,
  onResolved,
}: {
  selection?: MediaFileData | MediaPositionFileData | null;
  media?: MediaFileData;
  /** Runs after pending differences were resolved, so the listing can read the new health. */
  onResolved?: () => void;
}) => {
  const position = isArchivePosition(selection) ? selection.position : undefined;
  const selected = isMediaFile(selection) ? selection.media : undefined;
  // The header names the selected row: a Media's name or identity, or the Position's file name.
  const name = selection?.name || selected?.identity;
  const health = position?.health ?? PositionHealth.HEALTHY;
  return (
    <DetailSurface
      title={name || t`Media details`}
      icon={<StorageRoundedIcon fontSize="small" />}
      status={position ? { label: copyHealthLabel(health), color: health === PositionHealth.HEALTHY ? archiveColors.success : archiveColors.info } : undefined}
      preview={position?.signature.length ? <ContentPreview signature={position.signature} label={t`Preview of archived content`} reserveSpace /> : undefined}
    >
      {selected ? (
        <MediaContent media={selected} onResolved={onResolved} />
      ) : position ? (
        <PositionContent position={position} media={media?.media} />
      ) : (
        <div className="detail-surface-empty">
          <StorageRoundedIcon />
          <h3>{t`Select a Media or Position`}</h3>
        </div>
      )}
    </DetailSurface>
  );
};

/** One encryption value for every Tape surface; responses report key presence, never the key. */
export const tapeEncryption = (media: Media) => {
  const tape = media.profile?.kind.oneofKind === "tape" ? media.profile.kind.tape : undefined;
  if (!tape) return undefined;
  return media.encryptionKeySaved ? t`On` : t`Off`;
};

// Users see the storage format; the stored profile identifier stays in Technical details.

/**
 * Whether to offer Resolve differences: a Volume holds pending differences, and only a Volume read leaves any. A failed
 * probe offers it too, because the dialog reads the pending copies itself, reports a failure and offers Try again.
 */
const useHasPendingDifferences = (media: Media) => {
  const [pending, setPending] = useState(false);
  useEffect(() => {
    setPending(false);
    if (media.kind !== MediaKind.VOLUME) return;
    let current = true;
    mediaCli
      .listPositions({ id: media.id, directory: "", health: pendingHealth, limit: 1n })
      .response.then((reply) => current && setPending(reply.positions.length > 0))
      .catch(() => current && setPending(true));
    return () => {
      current = false;
    };
  }, [media.id, media.kind]);
  return pending;
};

const MediaContent = ({ media, onResolved }: { media: Media; onResolved?: () => void }) => {
  const pending = useHasPendingDifferences(media);
  const [resolving, setResolving] = useState(false);
  const mediaName = media.name || media.identity;
  const profile = media.profile?.kind;
  const serial = media.profile?.serialNumber ?? "";
  const tape = profile?.oneofKind === "tape" ? profile.tape : undefined;
  const tar = tapeTarOf(tape);
  const format = tapeFormatName(tape);
  const recordSize = tar?.recordBytes === undefined ? t`Unknown` : formatFilesize(tar.recordBytes);
  const readAccess = accessLabel(media.capabilities?.read);
  const writeAccess = accessLabel(media.capabilities?.write);
  const discLabel = profile?.oneofKind === "disc" ? (media.profile?.label ?? "") : "";
  const profileType = media.profile?.type ?? "";
  return (
    <div className="detail-surface-content">
      <section className="file-detail-facts-section">
        <dl className="file-detail-summary">
          <dt>{t`Type`}</dt>
          <dd>{mediaKindLabel(media.kind)}</dd>
          {tape && (
            <>
              <dt>{t`Format`}</dt>
              <dd>{tapeFormatLabel(format)}</dd>
              <dt>{t`Encryption`}</dt>
              <dd>{tapeEncryption(media)}</dd>
            </>
          )}
          {tar && (
            <>
              <dt>{t`Record mode`}</dt>
              <dd>
                {tar.recordMode === TapeRecordMode.FIXED
                  ? t({ message: "Fixed", context: "Record mode" })
                  : tar.recordMode === TapeRecordMode.VARIABLE
                    ? t({ message: "Variable", context: "Record mode" })
                    : t`Unknown`}
              </dd>
              <dt>{t`Record size`}</dt>
              <dd>{recordSize}</dd>
            </>
          )}
          <dt>{t`Capacity`}</dt>
          <dd>{formatFilesize(media.capacityBytes)}</dd>
          <dt>{t({ message: "Written", context: "Media bytes" })}</dt>
          <dd>{formatFilesize(media.writtenBytes)}</dd>
        </dl>
        {tape && (
          <p>
            <Link to="/settings/devices">{t`Device settings`}</Link>
          </p>
        )}
      </section>
      {media.seriesId > 0n && <SeriesContent media={media} />}
      {tape && <TapeWrites key={String(media.id)} mediaID={media.id} />}
      {pending && (
        <section className="file-detail-facts-section">
          <ActionRow>
            <Button variant="outlined" onClick={() => setResolving(true)}>
              {t`Resolve differences…`}
            </Button>
          </ActionRow>
        </section>
      )}
      {resolving && <ResolveDifferencesDialog mediaID={media.id} mediaName={mediaName} onClose={() => setResolving(false)} onResolved={() => onResolved?.()} />}
      <details className="technical-details file-detail-technical">
        <summary>{t`Technical details`}</summary>
        <dl className="file-detail-summary">
          <dt>{t`Identity`}</dt>
          <dd className="file-detail-path">{media.identity || "—"}</dd>
          {serial && (
            <>
              <dt>{t`Serial number`}</dt>
              <dd>{serial}</dd>
            </>
          )}
          {discLabel && (
            <>
              <dt>{t`Filesystem label`}</dt>
              <dd>{discLabel}</dd>
            </>
          )}
          {profileType && (
            <>
              <dt>{t`Type`}</dt>
              <dd>{profileType}</dd>
            </>
          )}
          <dt>{t`Access`}</dt>
          <dd>{t`${readAccess} read, ${writeAccess} write`}</dd>
          <dt>{t`Created`}</dt>
          <dd>{contentTime(media.createdAtNs || undefined)}</dd>
        </dl>
      </details>
    </div>
  );
};

/** A member's place in its Media series. */
const SeriesContent = ({ media }: { media: Media }) => {
  const { reply, loading, error, refresh } = useSeries(media.seriesId);
  const member = reply?.members.find((value) => value.media?.id === media.id);
  return (
    <section className="file-detail-facts-section" aria-label={t`Media series`}>
      <dl className="file-detail-summary">
        <dt>{t`Media series`}</dt>
        <dd>
          <Link to={`/media/series/${media.seriesId}`}>{reply?.series?.name ?? t`View series`}</Link>
        </dd>
        <dt>{t`Series number`}</dt>
        <dd>{String(media.seriesNumber)}</dd>
        <dt>{t`State`}</dt>
        <dd>{joinFacts(memberStates(media))}</dd>
        <dt>{t`Parity on Media`}</dt>
        <dd>{loading && !reply ? t`Loading…` : parityOnMedia(member, reply?.series?.m)}</dd>
        <dt>{t`Damaged, missing or unreadable parity shards`}</dt>
        <dd>{loading && !reply ? t`Loading…` : unhealthyParityShards(member)}</dd>
      </dl>
      {error && (
        <Feedback severity="error" action={<Button onClick={refresh}>{t`Retry`}</Button>}>
          {error}
        </Feedback>
      )}
    </section>
  );
};

const PositionContent = ({ position, media }: { position: Position; media?: Media }) => {
  const health = position.health ?? PositionHealth.HEALTHY;
  const normalCopy = health === PositionHealth.UNSPECIFIED || health === PositionHealth.HEALTHY;
  const mediaName = media ? media.name || media.identity : "";
  const mediaKind = media ? mediaKindLabel(media.kind) : "";
  const mediaLabel = media ? joinFacts([mediaName, mediaKind]) : "—";
  const checkedAt = position.checkedAtNs ? contentTime(position.checkedAtNs) : "";
  return (
    <div className="detail-surface-content">
      <section className="file-detail-facts-section">
        <dl className="file-detail-summary">
          <dt>{t`Media`}</dt>
          <dd>{mediaLabel}</dd>
          <dt>{t`Path`}</dt>
          <dd className="file-detail-path">{position.path}</dd>
          <dt>{t`Size`}</dt>
          <dd>{formatFilesize(position.sizeBytes)}</dd>
          <dt>{t`Size on Media`}</dt>
          <dd>{formatFilesize(sizeOnMedia(position))}</dd>
          <dt>{t`Modified`}</dt>
          <dd>{contentTime(position.mtimeNs || undefined)}</dd>
          <dt>{t`Written`}</dt>
          <dd>{contentTime(position.writtenAtNs || undefined)}</dd>
        </dl>
        {(position.checkedAtNs > 0n || position.healthJobId > 0n) && (
          <p className="product-muted">
            {position.checkedAtNs > 0n && t`Checked ${checkedAt}`}
            {position.healthJobId > 0n && (
              <>
                {" "}
                <a href={`/jobs/${position.healthJobId}`}>{t`Check results`}</a>
              </>
            )}
          </p>
        )}
        {!normalCopy && (
          <Alert severity="warning">
            {health === PositionHealth.DAMAGED || health === PositionHealth.UNREADABLE
              ? t`Not used by normal Restore. Advanced recovery can attempt this copy.`
              : t`Not used by normal Restore.`}
          </Alert>
        )}
      </section>
      {position.signature.length > 0 ? (
        <ContentCopies signature={position.signature} />
      ) : (
        <section className="file-detail-copies">
          <p className="product-muted">{t`This Position records no Signature, so its copies cannot be matched.`}</p>
        </section>
      )}
      <details className="technical-details file-detail-technical">
        <summary>{t`Technical details`}</summary>
        <dl className="file-detail-summary">
          <dt>{t`Permission`}</dt>
          <dd>{contentMode(position.mode)}</dd>
          <dt>SHA-256</dt>
          <dd className="file-detail-hash">{contentHex(position.sha256) || t`Not checked`}</dd>
          <dt>{t`Signature`}</dt>
          <dd className="file-detail-hash">{contentHex(position.signature) || t`Not checked`}</dd>
        </dl>
      </details>
    </div>
  );
};
