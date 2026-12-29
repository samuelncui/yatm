import { describe, expect, it } from "vitest";
import { TapeDeviceReport, TapeReadParameters } from "@/entity";
import {
  applyReadParametersForm,
  readParameterRows,
  readParametersForm,
  readParametersFormErrors,
  withReadParameters,
} from "./settings-device-read-parameters";
import { densityLabel, generationLabel } from "@/components/tape-density";

const density = { appliesTo: { densityCode: 88 } };

describe("read parameter form", () => {
  it("names the LTO generations and shows any other density as its code", () => {
    expect(densityLabel(0x58)).toBe("0x58 LTO-5");
    expect(densityLabel(0x5d)).toBe("0x5D LTO-M8");
    expect(densityLabel(0x99)).toBe("0x99");
    expect(generationLabel(0x58)).toBe("LTO-5");
    expect(generationLabel(0x99)).toBe("0x99");
  });

  it("shows bytes in decimal MB and stores edited values in bytes without touching the rest", () => {
    const original = TapeReadParameters.create({
      appliesTo: { densityCode: 88, driveSerial: "SN1" },
      geometry: { nominalWraps: 80 },
      positioning: { baseSeconds: 4.291234, streamingBytes: 18446744073709551615n },
      reading: { bytesPerSecond: 93123456.7 },
      completion: { fullSpanSeconds: 107 },
      sourceReference: "Calibration Job 12",
    });
    const initial = readParametersForm(original);
    expect(initial.streamingBytes).toBe("18446744073709.551615");
    expect(initial.bytesPerSecond).toBe("93.1234567");
    // Unchanged text keeps every stored value exactly.
    expect(applyReadParametersForm(original, initial)).toBe(original);
    const edited = applyReadParametersForm(original, {
      ...initial,
      streamingBytes: "32.5",
      bytesPerSecond: "140",
      baseSeconds: "",
      filemarkOverheadSeconds: "0",
    });
    expect(edited.positioning).toEqual({ streamingBytes: 32500000n });
    expect(edited.reading).toEqual({ bytesPerSecond: 140000000, filemarkOverheadSeconds: 0 });
    expect(edited.geometry).toEqual({ nominalWraps: 80 });
    expect(edited.completion).toEqual({ fullSpanSeconds: 107 });
    expect(edited.appliesTo).toEqual({ densityCode: 88, driveSerial: "SN1" });
    // An edited value no longer comes from that Calibration.
    expect(edited.sourceReference).toBe("");
  });

  it("carries fields the form does not show, including unknown wire fields", () => {
    const original = TapeReadParameters.fromBinary(
      new Uint8Array([...TapeReadParameters.toBinary(TapeReadParameters.create({ ...density, positioning: { baseSeconds: 4 } })), 0xf8, 0x06, 0x01]),
    );
    const marker = Symbol.for("protobuf-ts/unknown");
    expect((original as unknown as Record<symbol, unknown>)[marker]).toBeDefined();
    const initial = readParametersForm(original);
    const edited = applyReadParametersForm(original, { ...initial, baseSeconds: "5" });
    expect(edited.positioning?.baseSeconds).toBe(5);
    expect(TapeReadParameters.toBinary(edited)).toEqual(
      new Uint8Array([...TapeReadParameters.toBinary(TapeReadParameters.create({ ...density, positioning: { baseSeconds: 5 } })), 0xf8, 0x06, 0x01]),
    );
  });

  it("shows missing values as empty text", () => {
    expect(Object.values(readParametersForm(TapeReadParameters.create(density))).every((text) => text === "")).toBe(true);
  });

  it.each([
    ["baseSeconds", "-1", "Must be nonnegative."],
    ["baseSeconds", "abc", "Must be a finite number of seconds"],
    ["seekSecondsPerWrap", "1e20", "Must be a finite number of seconds"],
    ["fullSpanSeconds", "0", "Must be above 0."],
    ["bytesPerSecond", "0", "Must be finite and above 0."],
    ["bytesPerSecond", "-5", "Enter a nonnegative decimal number."],
    ["streamingBytes", "1.0000001", "Use at most six decimal places"],
    ["streamingBytes", "18446744073710", "Must be at most"],
    ["nominalWraps", "80.5", "Must be a whole number"],
    ["nominalWraps", "0", "Must be a whole number"],
  ])("rejects %s %j inline", (key, text, message) => {
    const form = readParametersForm(TapeReadParameters.create(density));
    const errors = readParametersFormErrors({ ...form, [key]: text });
    expect(errors[key]).toContain(message);
    expect(Object.keys(errors)).toEqual([key]);
  });

  it("accepts zero where the server does and an empty form", () => {
    const form = readParametersForm(TapeReadParameters.create(density));
    expect(readParametersFormErrors(form)).toEqual({});
    expect(readParametersFormErrors({ ...form, baseSeconds: "0", streamingBytes: "0", fixedSeconds: "0" })).toEqual({});
  });
});

const lto5 = TapeReadParameters.create({ ...density, positioning: { baseSeconds: 6.15 }, sourceReference: "built-in" });
const lto6 = TapeReadParameters.create({ appliesTo: { densityCode: 90 }, positioning: { baseSeconds: 6.15 }, sourceReference: "built-in" });
const own = TapeReadParameters.create({ ...density, positioning: { baseSeconds: 5 } });

describe("read parameters of a device", () => {
  it("has one row for each generation the drive reads, with the device's own values before the built-in ones", () => {
    const reported = TapeDeviceReport.create({ supportedDensityCodes: [70, 88] });
    expect(readParameterRows([own], [lto5, lto6], reported)).toEqual([TapeReadParameters.create({ appliesTo: { densityCode: 70 } }), own]);
    expect(readParameterRows([], [lto5, lto6], reported)[1]).toBe(lto5);
    // While the drive has reported nothing, every known generation is a row, and so is one the device has values for.
    const other = TapeReadParameters.create({ appliesTo: { densityCode: 0x99 } });
    expect(readParameterRows([other, own], [lto5, lto6])).toEqual([own, lto6, other]);
    // A cartridge the drive has loaded is a row in any case.
    expect(readParameterRows([], [lto5], TapeDeviceReport.create({ densityCode: 0x99 })).map((row) => row.appliesTo?.densityCode)).toEqual([88, 0x99]);
  });

  it("replaces only the values of one generation and stores none that equal the built-in ones", () => {
    const other = TapeReadParameters.create({ appliesTo: { densityCode: 90 }, positioning: { baseSeconds: 4 } });
    const next = TapeReadParameters.create({ ...density, positioning: { baseSeconds: 5.5 } });
    expect(withReadParameters([own, other], [lto5, lto6], next)).toEqual([next, other]);
    expect(withReadParameters([other], [lto5, lto6], next)).toEqual([other, next]);
    expect(withReadParameters([own, other], [lto5, lto6], lto5)).toEqual([other]);
    expect(withReadParameters([own, other], [lto5, lto6], { ...lto5, sourceReference: "" })).toEqual([other]);
    // A density without built-in values has none once every value is cleared.
    const cleared = TapeReadParameters.create({ appliesTo: { densityCode: 0x99 } });
    expect(withReadParameters([own, { ...cleared, positioning: { baseSeconds: 4 } }], [lto5], cleared)).toEqual([own]);
  });
});
