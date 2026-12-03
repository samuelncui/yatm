import { useLocation } from "react-router";
import { ScanForm } from "@/components/scan-form";
import { initialScan } from "@/components/scan-input";
import { scanJobCli } from "@/api";
import { JobCreationLoader, readCreationEntries } from "@/components/job-creation";
import type { InitialScan } from "@/components/scan-input";
import { useLatestCreation } from "@/components/latest-creation";
import { lastScan } from "@/components/scan-preferences";
import { ScanSignaturePolicy } from "@/entity";
import type { TapeReadInput } from "@/components/scan-tape-read";
import { deviceKey, specDevice } from "@/components/scan-device-select";

const loadCreation = async (id: bigint, signal: AbortSignal): Promise<InitialScan> => {
  const { request, unavailableReason } = await scanJobCli.getCreation({ id, latest: false }, { abort: signal }).response;
  signal.throwIfAborted();
  if (!request?.spec) throw new Error(unavailableReason || "The original Scan inputs are unavailable. Choose the sources and options again.");
  const spec = request.spec;
  const entries = await readCreationEntries(spec.selections, [], signal);
  const device = specDevice(spec);
  // The recorded request never carries the key, so the user enters it again.
  const tape = spec.target?.profile?.kind.oneofKind === "tape" ? spec.target.profile.kind.tape : undefined;
  const tapeRead: TapeReadInput | undefined =
    tape?.format.oneofKind === "tar"
      ? { format: "tar_pax_v1", options: { ...tape.format.tar }, key: "" }
      : tape?.format.oneofKind === "ltfs"
        ? { format: "ltfs_v1", options: {}, key: "" }
        : undefined;
  return {
    target: device
      ? { kind: "device", id: deviceKey(device) }
      : {
          kind: "files",
          entries: entries.map((entry) => ({
            selection: entry.selection!,
            name: entry.name,
            path: entry.path,
            isDir: entry.isDir,
            unavailableReason: entry.unavailableReason,
          })),
        },
    options: {
      // A Tape or Disc Scan takes no signature policy; another source starts from the default.
      signaturePolicy: spec.signaturePolicy || ScanSignaturePolicy.FILL_MISSING,
      resultPolicy: spec.resultPolicy,
      previewPolicy: spec.previewPolicy,
      // A Job created before this choice existed wrote the cache.
      writeSignatureCache: spec.writeSignatureCache ?? true,
    },
    explicit: true,
    error: "",
    priority: request.priority,
    creationReason: unavailableReason,
    tapeRead,
    scriptGroup: spec.target?.scriptGroup,
  };
};

const loadLatest = async (signal: AbortSignal) => {
  const { request } = await scanJobCli.getCreation({ id: 0n, latest: true }, { abort: signal }).response;
  return request?.spec && lastScan(request.spec);
};

/** A new Scan starts from the source and options of the most recently created Scan. */
const NewScan = ({ search, state }: { search: string; state: unknown }) => {
  const latest = useLatestCreation(loadLatest);
  if (!latest.settled) return null;
  return <ScanForm initial={initialScan(new URLSearchParams(search), state, latest.value)} />;
};

const ScanEntry = ({ search, state }: { search: string; state: unknown }) => {
  const id = new URLSearchParams(search).get("recreate");
  if (id !== null)
    return (
      <JobCreationLoader id={id} load={loadCreation} cancelTo="/scan">
        {(creation) => <ScanForm initial={creation} />}
      </JobCreationLoader>
    );
  return <NewScan search={search} state={state} />;
};

export const ScanBrowser = () => {
  const route = useLocation();
  return <ScanEntry key={route.key} search={route.search} state={route.state} />;
};
