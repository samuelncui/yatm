import { describe, expect, it } from "vitest";
import { FileScope, FileSelection, MediaKind, PreviewPolicy, ScanJobSpec, ScanResultPolicy as Result, ScanSignaturePolicy as Signature } from "@/entity";
import { lastScan, resultForSource } from "./scan-preferences";

const location = (path = "", scope = FileScope.ALL, locationId = 9007199254740993n) =>
  FileSelection.create({ target: { oneofKind: "location", location: { locationId, path } }, scope });
const options = {
  signaturePolicy: Signature.KNOWN_ONLY,
  resultPolicy: Result.REPORT_ONLY,
  previewPolicy: PreviewPolicy.MISSING_ONLY,
  writeSignatureCache: false,
};

describe("lastScan", () => {
  it.each([
    ["a Tape drive", { kind: MediaKind.TAPE, device: "/dev/nst0" }, "tape:/dev/nst0"],
    ["a Disc drive", { kind: MediaKind.DISC, device: "/dev/sr0" }, "disc:/dev/sr0"],
    ["a Hard disk", { kind: MediaKind.VOLUME, device: "/dev/disk/by-id/ata-A" }, "volume:/dev/disk/by-id/ata-A"],
  ])("takes the device key and every option from a Scan of %s", (_, target, id) => {
    expect(lastScan(ScanJobSpec.create({ ...options, target }))).toEqual({
      kind: "device",
      id,
      signaturePolicy: Signature.KNOWN_ONLY,
      resultPolicy: Result.REPORT_ONLY,
      previewPolicy: PreviewPolicy.MISSING_ONLY,
      writeSignatureCache: false,
    });
  });

  it("takes a whole Location from its single root selection without losing a large ID", () => {
    expect(lastScan(ScanJobSpec.create({ ...options, selections: [location()] }))).toMatchObject({ kind: "location", id: "9007199254740993" });
  });

  it.each([
    ["no selection", []],
    ["a folder inside a Location", [location("Projects")]],
    ["a narrower scope", [location("", FileScope.SAVED)]],
    ["several selections", [location(), location("", FileScope.ALL, 2n)]],
    ["a Library selection", [FileSelection.create({ target: { oneofKind: "library", library: { fileId: 7n } }, scope: FileScope.ALL })]],
  ])("leaves the Location unset after a Scan of %s while keeping its options", (_, selections) => {
    expect(lastScan(ScanJobSpec.create({ ...options, selections }))).toMatchObject({ kind: "location", id: "", signaturePolicy: Signature.KNOWN_ONLY });
  });

  it("writes the signature cache when the Scan was created before that choice existed", () => {
    const target = { kind: MediaKind.VOLUME, device: "/dev/disk/by-id/ata-A" };
    expect(lastScan(ScanJobSpec.create({ target })).writeSignatureCache).toBe(true);
    expect(lastScan(ScanJobSpec.create({ target, writeSignatureCache: true })).writeSignatureCache).toBe(true);
  });
});

describe("resultForSource", () => {
  it.each([
    ["location", undefined, Result.PUBLISH_ORIGINALS],
    ["files", Result.UNSPECIFIED, Result.PUBLISH_ORIGINALS],
    ["location", Result.REPORT_ONLY, Result.REPORT_ONLY],
    ["files", Result.REPORT_ONLY, Result.REPORT_ONLY],
    ["device", undefined, Result.UNSPECIFIED],
    ["device", Result.PUBLISH_ORIGINALS, Result.UNSPECIFIED],
    ["device", Result.REPORT_ONLY, Result.UNSPECIFIED],
    ["media", Result.REPORT_ONLY, Result.UNSPECIFIED],
  ])("maps a %s source with result %s to %s", (kind, result, expected) => {
    expect(resultForSource(kind, result)).toBe(expected);
  });
});
