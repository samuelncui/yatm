import { t } from "@lingui/core/macro";
import type { FileData } from "@samuelncui/chonky";
import { GrpcWebFetchTransport } from "@protobuf-ts/grpcweb-transport";
import {
  ArchiveJobServiceClient,
  CalibrationJobServiceClient,
  JobServiceClient,
  MediaAccess,
  MediaKind,
  RestoreJobServiceClient,
  ScanJobServiceClient,
  FilesServiceClient,
  LibraryServiceClient,
  LocationServiceClient,
  MediaServiceClient,
  PreviewServiceClient,
  SettingsServiceClient,
} from "@/entity";
import type { Media, Position } from "@/entity";
import { mediaKindLabel } from "@/media-kind";

import { dateFromNs } from "@/tools/time";
import { formatFilesize, joinFacts } from "@/tools/tools";

export const MODE_DIR = 2147483648n; // d: is a directory

const apiBase: string = (() => {
  const base = (window as any).apiBase as string;
  if (!base || base === "%%API_BASE%%") {
    return "http://localhost:5173/services";
  }
  return base;
})();

export const fileBase: string = (() => {
  return apiBase.replace("/services", "/files");
})();

const transport = new GrpcWebFetchTransport({
  baseUrl: apiBase,
  format: "binary",
});

export const cli = new LibraryServiceClient(transport);
export const mediaCli = new MediaServiceClient(transport);
export const previewCli = new PreviewServiceClient(transport);
export const jobCli = new JobServiceClient(transport);
export const archiveJobCli = new ArchiveJobServiceClient(transport);
export const restoreJobCli = new RestoreJobServiceClient(transport);
export const scanJobCli = new ScanJobServiceClient(transport);
export const calibrationJobCli = new CalibrationJobServiceClient(transport);
export const filesCli = new FilesServiceClient(transport);
export const locationCli = new LocationServiceClient(transport);
export const settingsCli = new SettingsServiceClient(transport);
(window as any).cli = {
  service: cli,
  jobs: jobCli,
  archiveJobs: archiveJobCli,
  restoreJobs: restoreJobCli,
  scanJobs: scanJobCli,
  calibrationJobs: calibrationJobCli,
  locations: locationCli,
  files: filesCli,
};

export const Root: FileData = {
  id: "0",
  // Read on use, after the language catalog is loaded.
  get name() {
    return t`Library`;
  },
  isDir: true,
  openable: true,
  selectable: true,
  draggable: true,
  droppable: true,
};

export type LibraryFileData = FileData & {
  parentId: string;
  tags: string[];
  note: string;
  detailsAvailable: true;
};

export type MediaPositionFileData = FileData & {
  /** The Position this browser row stands for; its detail reads these facts. */
  position: Position;
  detailsAvailable: boolean;
};

export type MediaFileData = FileData & {
  isMedia: true;
  /** The Media this browser row stands for; its detail reads these facts. */
  media: Media;
};

export const isMediaFile = (file: FileData | null | undefined): file is MediaFileData => file?.isMedia === true;

export const isArchivePosition = (file: FileData | null | undefined): file is MediaPositionFileData =>
  !!file && typeof file.position?.id === "bigint" && !file.isDir;

export function convertMedia(media: Array<Media>): MediaFileData[] {
  return media.map((value) => {
    const label = mediaCapabilityLabel(value);
    return {
      id: `${value.id}`,
      name: value.name || value.identity,
      details: [label],
      ext: "",
      isDir: true,
      isHidden: false,
      openable: true,
      selectable: true,
      draggable: false,
      droppable: false,
      size: Number(value.writtenBytes),
      modDate: dateFromNs(value.createdAtNs),
      modDateNs: value.createdAtNs,
      isMedia: true,
      media: value,
    };
  });
}

/** The disk type recorded for a Volume; its kind names one whose type is unknown. */
function volumeTypeLabel(volume: Media): string {
  if (volume.profile?.type) return volume.profile.type;
  const sequential = volume.profile?.kind.oneofKind === "volume" && volume.profile.kind.volume.sequentialWrite;
  return sequential ? "HM-SMR" : mediaKindLabel(volume.kind);
}

function mediaCapabilityLabel(media: Media): string {
  const kind = media.kind === MediaKind.VOLUME ? volumeTypeLabel(media) : mediaKindLabel(media.kind);
  // A burned Disc keeps the blank disc's capacity but is closed, so it has no free space to show.
  if (media.kind === MediaKind.DISC || media.capacityBytes <= 0n) return kind;
  const space = volumeSpaceLabel(media);
  return joinFacts([kind, space]);
}

/** A Volume's remaining capacity, as a Tape's. */
export const volumeSpaceLabel = (volume: Media): string => {
  const space = formatFilesize(volume.capacityBytes > volume.writtenBytes ? volume.capacityBytes - volume.writtenBytes : 0n);
  return t`${space} available`;
};

export function accessLabel(access?: MediaAccess): string {
  switch (access) {
    case MediaAccess.CONCURRENT_RANDOM:
      return t`concurrent random`;
    case MediaAccess.RANDOM:
      return t`random`;
    case MediaAccess.SEQUENTIAL:
      return t`sequential`;
    default:
      return t`unknown`;
  }
}

export function convertPositions(positions: Array<Position>): MediaPositionFileData[] {
  return positions.map((posi) => {
    const isDir = (posi.mode & MODE_DIR) > 0;
    const detailsAvailable = !isDir;
    const name = isDir ? splitPath(posi.path.slice(0, -1)) : splitPath(posi.path);

    return {
      id: `${posi.mediaId}:${posi.path}`,
      name: name,
      ext: extname(name),
      isDir: isDir,
      isHidden: false,
      openable: isDir || detailsAvailable,
      selectable: true,
      draggable: false,
      droppable: false,
      // A directory on Media holds no size and no time.
      size: isDir ? undefined : Number(posi.sizeBytes),
      modDate: isDir ? undefined : dateFromNs(posi.writtenAtNs),
      modDateNs: isDir ? undefined : posi.writtenAtNs,
      detailsAvailable,
      position: posi,
    };
  });
}

function splitPath(filename: string): string {
  const idx = filename.lastIndexOf("/");
  if (idx < 0) {
    return filename;
  }
  return filename.slice(idx + 1);
}

function extname(filename: string): string {
  const idx = filename.lastIndexOf(".");
  if (idx < 0) {
    return "";
  }
  return filename.slice(idx);
}
