import { t } from "@lingui/core/macro";
import { MediaProfile, type InspectDeviceResponse, type Media, type TapeProfile, type TarFormat } from "@/entity";

/** Formats YATM writes. */
export const writableTapeFormats = ["ltfs_v1", "tar_pax_v1"];
/** The format FORMAT uses when a device has no saved default. */
export const defaultTapeFormat = "tar_pax_v1";

/** The Tape profile of a Media, when it is a Tape. */
export const tapeProfileOf = (media?: Media): TapeProfile | undefined => (media?.profile?.kind.oneofKind === "tape" ? media.profile.kind.tape : undefined);
/** The user-facing format name of a Tape profile; empty when it records none. */
export const tapeFormatName = (tape?: TapeProfile) => (tape?.format.oneofKind === "ltfs" ? "ltfs_v1" : tape?.format.oneofKind === "tar" ? "tar_pax_v1" : "");
/** The record policy of a tar Tape profile. */
export const tapeTarOf = (tape?: TapeProfile): TarFormat | undefined => (tape?.format.oneofKind === "tar" ? tape.format.tar : undefined);
/** A Tape profile of a user-facing format name; tar takes its record fields and tar needs a key to read. */
export const tapeProfileFor = (format: string, tar?: TarFormat, encryptionKey = ""): MediaProfile =>
  MediaProfile.create({
    kind: {
      oneofKind: "tape",
      tape: { format: format === "tar_pax_v1" ? { oneofKind: "tar", tar: tar ?? {} } : { oneofKind: "ltfs", ltfs: {} }, encryptionKey },
    },
  });
export const tapeFormatOf = (media?: Media) => tapeFormatName(tapeProfileOf(media));
export const isWritableTapeFormat = (format: string) => writableTapeFormats.includes(format);
export const isLtfsFormat = (format: string) => format === "ltfs_v1";
export const tapeFormatLabel = (format: string) => (isLtfsFormat(format) ? "LTFS" : format === "tar_pax_v1" ? "Tar" : format || t`Unknown`);

// LTFS needs the partitions LTO-5 (density code 0x58) introduced; later LTO generations report higher codes.
const ltfsMinimumDensity = 0x58;
export const ltfsUnsupportedReason = () => t`This drive does not support LTFS (needs LTO-5 or later).`;

/** Whether the report knows the drive supports no LTO-5 or later density; unknown densities keep LTFS available. */
export const ltfsUnsupported = (report?: InspectDeviceResponse | null): boolean => {
  const codes = report?.report.oneofKind === "tape" ? report.report.tape.supportedDensityCodes : [];
  return codes.length > 0 && Math.max(...codes) < ltfsMinimumDensity;
};
