import { TapeProfile, TapeRecordMode, TarFormat } from "../entity";

/** A Tape profile of a user-facing format name; tar takes `tar` or a variable 262144-byte record. */
export const tapeProfile = (format: "ltfs_v1" | "tar_pax_v1", extra: { encryptionKey?: string; tar?: TarFormat } = {}): TapeProfile =>
  TapeProfile.create({
    encryptionKey: extra.encryptionKey ?? "",
    format:
      format === "tar_pax_v1"
        ? { oneofKind: "tar", tar: extra.tar ?? { recordMode: TapeRecordMode.VARIABLE, recordBytes: 262144 } }
        : { oneofKind: "ltfs", ltfs: {} },
  });
