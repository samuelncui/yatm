import { FileScope, PreviewPolicy, ScanResultPolicy, ScanSignaturePolicy, type ScanJobSpec } from "@/entity";
import { deviceKey, specDevice } from "./scan-device-select";

/** The source and options of the most recently created Scan, which a new Scan starts from. */
export type LastScan = {
  kind: "location" | "device";
  // A whole Location's ID, or a device key; empty when that Scan read selected files, which a new
  // Scan does not repeat.
  id: string;
  signaturePolicy: ScanSignaturePolicy;
  resultPolicy: ScanResultPolicy;
  previewPolicy: PreviewPolicy;
  writeSignatureCache: boolean;
};

export function lastScan(spec: ScanJobSpec): LastScan {
  const [selection] = spec.selections;
  const whole =
    spec.selections.length === 1 && selection.target.oneofKind === "location" && selection.target.location.path === "" && selection.scope === FileScope.ALL
      ? String(selection.target.location.locationId)
      : "";
  const device = specDevice(spec);
  return {
    kind: device ? "device" : "location",
    id: device ? deviceKey(device) : whole,
    signaturePolicy: spec.signaturePolicy,
    resultPolicy: spec.resultPolicy,
    previewPolicy: spec.previewPolicy,
    // A Job created before this choice existed wrote the cache.
    writeSignatureCache: spec.writeSignatureCache ?? true,
  };
}

/** A Location or Library Scan reports or publishes originals; a Media Scan records its result to the Media. */
export function resultForSource(kind: string, result?: ScanResultPolicy) {
  if (kind === "device" || kind === "media") return ScanResultPolicy.UNSPECIFIED;
  if (result === ScanResultPolicy.REPORT_ONLY) return result;
  return ScanResultPolicy.PUBLISH_ORIGINALS;
}
