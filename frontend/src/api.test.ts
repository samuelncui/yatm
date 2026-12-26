import { describe, expect, it } from "vitest";

import { convertMedia, convertPositions, MODE_DIR } from "@/api";
import { Media, MediaAccess, MediaKind, Position } from "@/entity";
import { tapeProfile } from "@/test/media-profile";

it("keeps original ns for row sorting and converts Media and Position dates only for display", () => {
  const ns = 1_700_000_000_123_999_999n;
  const rows = [...convertMedia([Media.create({ createdAtNs: ns })]), ...convertPositions([Position.create({ writtenAtNs: ns })])];
  for (const row of rows) {
    expect(row.modDateNs).toBe(ns);
    expect(row.modDate).toEqual(new Date("2023-11-14T22:13:20.123Z"));
  }
});

describe("convertMedia", () => {
  it("shows access and online-read behavior", () => {
    const volume = Media.create({
      id: 1n,
      kind: MediaKind.VOLUME,
      identity: "11111111-1111-1111-1111-111111111111",
      name: "Offline Disk",
      capacityBytes: 1000n,
      writtenBytes: 400n,
      capabilities: { read: MediaAccess.CONCURRENT_RANDOM, write: MediaAccess.SEQUENTIAL },
      profile: { kind: { oneofKind: "volume", volume: { sequentialWrite: true } } },
    });
    const tape = Media.create({
      id: 2n,
      kind: MediaKind.TAPE,
      identity: "ABC001",
      capabilities: { read: MediaAccess.SEQUENTIAL, write: MediaAccess.SEQUENTIAL },
      profile: { kind: { oneofKind: "tape", tape: tapeProfile("ltfs_v1", { encryptionKey: "key" }) } },
    });

    expect(convertMedia([volume])[0]?.name).toBe("Offline Disk");
    expect(convertMedia([volume])[0]?.details).toContain("HM-SMR · 600 B available");
    expect(convertMedia([tape])[0]?.name).toBe("ABC001");
    expect(convertMedia([tape])[0]?.details).toContain("Tape");

    const disc = Media.create({
      id: 3n,
      kind: MediaKind.DISC,
      identity: "disc-digest",
      capabilities: { read: MediaAccess.RANDOM, write: MediaAccess.SEQUENTIAL },
      profile: { kind: { oneofKind: "disc", disc: {} }, label: "PHOTOS" },
    });
    expect(convertMedia([disc])[0]?.details).toContain("Disc");

    // A Volume shows its recorded disk type, and never a guessed one.
    const disk = (type: string) =>
      Media.create({ id: 5n, kind: MediaKind.VOLUME, identity: "x", profile: { type, kind: { oneofKind: "volume", volume: { sequentialWrite: false } } } });
    expect(convertMedia([disk("SSD"), disk("HDD"), disk("")]).map((file) => file.details)).toEqual([["SSD"], ["HDD"], ["Volume"]]);

    // A burned Disc keeps the blank disc's capacity but has no space left to offer.
    const sized = (kind: MediaKind) => Media.create({ id: 4n, kind, identity: "x", capacityBytes: 1000n, writtenBytes: 400n });
    expect(convertMedia([sized(MediaKind.TAPE)])[0]?.details).toContain("Tape · 600 B available");
    expect(convertMedia([sized(MediaKind.DISC)])[0]?.details).toEqual(["Disc"]);
  });
});

describe("convertPositions", () => {
  it("exposes physical content without inventing a Library File owner", () => {
    const linked = Position.create({ id: 42n, mediaId: 3n, path: "linked.txt", signature: new Uint8Array([0, 255]) });
    const unlinked = Position.create({ mediaId: 3n, path: "unlinked.txt" });
    const directory = Position.create({ mediaId: 3n, path: "folder/", mode: MODE_DIR });

    const [linkedFile, unlinkedFile, directoryFile] = convertPositions([linked, unlinked, directory]);

    expect(linkedFile).toMatchObject({ position: linked, detailsAvailable: true, openable: true });
    expect(unlinkedFile).toMatchObject({ detailsAvailable: true, openable: true });
    expect(unlinkedFile).not.toHaveProperty("libraryFileId");
    expect(directoryFile).toMatchObject({ detailsAvailable: false, openable: true, size: undefined, modDate: undefined, modDateNs: undefined });
  });
});
