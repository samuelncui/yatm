import { t } from "@lingui/core/macro";
import { useCallback, useEffect, useRef, useState } from "react";
import { restoreJobCli } from "@/api";
import { FileOperationRef, FileScope, FileSelection, EstimateRestoreJobRequest, type RestoreVersionResolution } from "@/entity";
import { filesPage } from "@/components/files-browser";
import { associatedLibraryFileID, selectionForFile } from "@/components/location-files";
import type { SelectionEntry } from "@/components/selection-waitlist";
import { errorMessage } from "@/tools";

function directoryReference(selection: FileSelection): FileOperationRef {
  const target = selection.target;
  switch (target.oneofKind) {
    case "library":
      return FileOperationRef.create({ target: { oneofKind: "fileId", fileId: target.library.fileId } });
    case "location":
      return FileOperationRef.create({
        target: {
          oneofKind: "location",
          location: {
            locationId: target.location.locationId,
            path: target.location.path,
          },
        },
      });
    default:
      throw new Error(t`This selection has no directory reference.`);
  }
}

/** Resolves the automatic version of each library file in batches, progressively, keyed on the file IDs and the cutoff; stale replies are dropped. */
export function useVersionResolutions(fileIDs: string[], cutoff?: bigint) {
  const [versions, setVersions] = useState<{ key: string; resolutions: RestoreVersionResolution[] }>({ key: "", resolutions: [] });
  const versionKey = fileIDs.length ? JSON.stringify([fileIDs, cutoff?.toString()]) : "";
  const [error, setError] = useState("");
  const [attempt, setAttempt] = useState(0);
  useEffect(() => {
    if (!versionKey) return;
    let active = true;
    setError("");
    const [ids, before] = JSON.parse(versionKey) as [string[], string | null];
    void (async () => {
      let resolutions: RestoreVersionResolution[] = [];
      for (let offset = 0; offset < ids.length; offset += 100) {
        const result = await restoreJobCli.estimate(
          EstimateRestoreJobRequest.create({
            selections: ids
              .slice(offset, offset + 100)
              .map((id) => FileSelection.create({ target: { oneofKind: "library", library: { fileId: BigInt(id) } }, scope: FileScope.ALL })),
            versionPolicy: { beforeAtNs: before == null ? undefined : BigInt(before) },
          }),
        ).response;
        if (!active) return;
        if (!result.result) throw new Error(t`Selection estimate is missing`);
        resolutions = [...resolutions, ...result.result.resolvedVersions];
        setVersions({ key: versionKey, resolutions });
      }
    })().catch((cause) => {
      if (active) setError(errorMessage(cause, t`Could not resolve saved versions`));
    });
    return () => {
      active = false;
    };
  }, [versionKey, attempt]);
  return {
    resolutions: versions.key === versionKey ? versions.resolutions : [],
    error: versionKey ? error : "",
    retry: () => setAttempt((value) => value + 1),
  };
}

export function useWaitlistDirectory(directory: SelectionEntry | undefined, restore: boolean, cutoff?: bigint) {
  const [page, setPage] = useState<{ key: string; entries: SelectionEntry[]; cursor: string }>({ key: "", entries: [], cursor: "" });
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");
  const sequence = useRef(0);
  const pending = useRef(false);
  const selection = directory?.selection;
  const key = selection ? FileSelection.toJsonString(selection) : "";
  const path = directory?.path ?? "";
  const load = useCallback(
    async (cursor = "") => {
      if (!key) return;
      const request = ++sequence.current;
      pending.current = true;
      setLoading(true);
      setError("");
      try {
        const selection = FileSelection.fromJsonString(key);
        const result = await filesPage(directoryReference(selection), selection.scope, cursor);
        if (request !== sequence.current) return;
        const entries = result.files.map((file): SelectionEntry => {
          const child = file.selectable === false ? undefined : selectionForFile(file, result.scope);
          return {
            key: child ? FileSelection.toJsonString(child) : file.id,
            name: file.name,
            path: [path, file.name].filter(Boolean).join("/"),
            isDir: file.isDir,
            selection: child,
            fileID: child && !file.isDir ? associatedLibraryFileID(file) : undefined,
            unavailableReason: child ? undefined : file.status?.label,
            size: file.size,
          };
        });
        setPage((current) => ({ key, entries: cursor && current.key === key ? [...current.entries, ...entries] : entries, cursor: result.nextCursor }));
      } catch (error) {
        if (request !== sequence.current) return;
        setPage({ key, entries: [], cursor: "" });
        setError(errorMessage(error, t`Could not load selected folder`));
      } finally {
        if (request === sequence.current) {
          pending.current = false;
          setLoading(false);
        }
      }
    },
    [key, path],
  );
  useEffect(() => {
    const requests = sequence;
    const inFlight = pending;
    void load();
    return () => {
      requests.current++;
      inFlight.current = false;
    };
  }, [load]);
  const visible = page.key === key ? page.entries : [];
  const versions = useVersionResolutions(restore && key ? visible.flatMap((entry) => (entry.fileID ? [entry.fileID] : [])) : [], cutoff);
  return {
    entries: visible,
    loading: !!key && (loading || page.key !== key),
    error: key ? error || versions.error : "",
    resolutions: versions.resolutions,
    loadMore: () => {
      if (page.key === key && page.cursor && !pending.current && !error) void load(page.cursor);
    },
    retry: () => {
      if (error) void load();
      else versions.retry();
    },
  };
}
