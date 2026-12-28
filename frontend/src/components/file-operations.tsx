import { i18n, type MessageDescriptor } from "@lingui/core";
import { msg, t } from "@lingui/core/macro";
import { useCallback, useEffect, useRef, useState } from "react";
import { toast, type Id } from "react-toastify";
import type { FileData } from "@samuelncui/chonky";
import { filesCli } from "@/api";
import { FileOperationKind, FileOperationOutcome, FileOperationRef, FileOperationSpec, type FileOperationSummary, type KeepIdenticalRequest } from "@/entity";
import { fileLocationReference } from "@/components/location-files";
import { allowsFileOperation, inLibraryTrash } from "@/components/files-browser";
import { errorMessage, joinFacts } from "@/tools";

export function fileOperationReference(file: FileData): FileOperationRef {
  if (FileOperationRef.is(file.operationReference)) return FileOperationRef.clone(file.operationReference);
  if (file.physicalLocationID) return FileOperationRef.create({ target: { oneofKind: "location", location: fileLocationReference(file) } });
  throw new Error(t`File reference is missing. Refresh this folder.`);
}

function sameScope(left: FileOperationRef, right: FileOperationRef): boolean {
  if (left.target.oneofKind === "fileId") return right.target.oneofKind === "fileId";
  if (left.target.oneofKind !== "location" || right.target.oneofKind !== "location") return false;
  return left.target.location.locationId === right.target.location.locationId;
}

/**
 * Whether Copy can be asked for a Library entry: any one outside Trash. A File without a saved version is among
 * them, so that a selection holding it is refused with the reason rather than copied without it.
 */
export const canRequestCopy = (file: FileData | null | undefined): boolean => allowsFileOperation(file, FileOperationKind.MOVE) && !inLibraryTrash(file);

/** Refuses, as the server does, a selection holding a File the listing offers no Copy for, naming the first by name. */
export function requireSavedVersions(files: FileData[]) {
  const unsaved = files.filter((file) => !allowsFileOperation(file, FileOperationKind.COPY)).map((file) => file.name);
  if (!unsaved.length) return;
  const name = unsaved.sort()[0];
  throw new Error(t`A File without a saved version cannot be copied, since there is nothing to restore: ${name}`);
}

type Clipboard = { kind: FileOperationKind; files: FileData[] };
export function canPasteFiles(clipboard: Clipboard | undefined, destination: FileData | null | undefined): boolean {
  const kind = clipboard?.kind;
  if ((kind !== FileOperationKind.MOVE && kind !== FileOperationKind.COPY) || !clipboard?.files.length || !destination?.isDir) return false;
  if (!allowsFileOperation(destination, FileOperationKind.MKDIR)) return false;
  try {
    const target = fileOperationReference(destination);
    return clipboard.files.every((file) => allowsFileOperation(file, kind) && sameScope(fileOperationReference(file), target));
  } catch {
    return false;
  }
}

const operationLabels: Partial<Record<FileOperationKind, MessageDescriptor>> = {
  [FileOperationKind.MOVE]: msg`Moving…`,
  [FileOperationKind.COPY]: msg`Copying…`,
  [FileOperationKind.REMOVE]: msg`Deleting…`,
  [FileOperationKind.MKDIR]: msg`Creating folder…`,
};

export type PermanentRemoval = { files: bigint; directories: bigint; versions: bigint };

/** A dry run of a permanent Remove: it changes nothing and states what the Remove would delete. */
export async function countPermanentRemoval(sources: FileOperationRef[], signal?: AbortSignal): Promise<PermanentRemoval> {
  const call = filesCli.remove({ sources, dryrun: true, permanent: true }, { abort: signal });
  let summary: FileOperationSummary | undefined;
  for await (const update of call.responses) {
    const result = update.result;
    if (result?.entry?.error) throw new Error(`${result.entry.sourcePath}: ${result.entry.error}`);
    if (result?.summary) summary = result.summary;
  }
  await call;
  if (!summary?.completed) throw new Error(t`Operation did not complete`);
  return { files: summary.fileCount, directories: summary.directoryCount, versions: summary.versionCount };
}

/** Library and disk organization share request, feedback and refresh behavior. */
export const useFileOperations = (onComplete: () => Promise<void>) => {
  const [clipboard, setClipboard] = useState<Clipboard>();
  const active = useRef<{ notification?: Id } | undefined>(undefined);
  const mounted = useRef(true);
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      if (active.current?.notification !== undefined) toast.dismiss(active.current.notification);
    };
  }, []);

  const execute = useCallback(
    async (kind: FileOperationKind, createCall: () => Pick<ReturnType<typeof filesCli.remove>, "responses"> & PromiseLike<unknown>, rename = false) => {
      if (active.current) throw new Error(t`Another file operation is in progress`);
      const operation = { notification: undefined as Id | undefined };
      active.current = operation;
      // The server finishes an accepted operation even if this page goes away, so it offers no cancel.
      const timer = window.setTimeout(() => {
        if (!mounted.current || active.current !== operation) return;
        operation.notification = toast.info(<span>{rename ? t`Renaming…` : operationLabels[kind] ? i18n._(operationLabels[kind]) : t`Working…`}</span>, {
          autoClose: false,
          closeButton: false,
          closeOnClick: false,
          draggable: false,
        });
      }, 500);
      let summary: FileOperationSummary | undefined;
      let entryError = "";
      let failure: Error | undefined;
      try {
        const call = createCall();
        for await (const update of call.responses) {
          const result = update.result;
          if (!result) throw new Error(t`File operation result is missing`);
          if (result.entry && result.entry.outcome !== FileOperationOutcome.SUCCEEDED && result.entry.error && !entryError) {
            entryError = `${result.entry.sourcePath || result.entry.targetPath}: ${result.entry.error}`;
          }
          if (result.summary) summary = result.summary;
        }
        await call;
        if (!summary?.completed) throw new Error(t`Operation did not complete`);
        const failedCount = String(summary.failedCount);
        const pendingCount = String(summary.publicationPendingCount);
        const unprocessedCount = String(summary.unprocessedCount);
        const issues = [
          summary.failedCount > 0n ? t`${failedCount} failed` : "",
          summary.publicationPendingCount > 0n ? t`${pendingCount} Library updates incomplete` : "",
          summary.unprocessedCount > 0n ? t`${unprocessedCount} not processed` : "",
        ].filter(Boolean);
        if (issues.length) throw new Error([joinFacts(issues), entryError].filter(Boolean).join(": "));
        // A copy succeeds while leaving files out, so its finished message states how many.
        if (kind === FileOperationKind.COPY && mounted.current) {
          const unsavedCount = String(summary.unsavedCount);
          const existingCount = String(summary.existingCount);
          toast.success(t`Copy finished. Left out without a saved version: ${unsavedCount}. Already there: ${existingCount}.`);
        }
      } catch (error) {
        failure = new Error(errorMessage(error, t`File operation failed`));
      } finally {
        window.clearTimeout(timer);
        if (operation.notification !== undefined) toast.dismiss(operation.notification);
        // A failed batch may still have completed entries.
        if (mounted.current) {
          try {
            await onComplete();
          } catch (error) {
            const message = errorMessage(error, t`unknown refresh error`);
            if (failure) {
              const previous = failure.message;
              failure = new Error(t`${previous}. Refresh failed: ${message}`);
            } else toast.error(t`Operation succeeded, but refresh failed: ${message}`);
          }
        }
        active.current = undefined;
      }
      if (failure) throw failure;
    },
    [onComplete],
  );

  const start = useCallback(
    async (spec: FileOperationSpec, permanent = false, mergeFiles = false) => {
      if (active.current) throw new Error(t`Another file operation is in progress`);
      if (![FileOperationKind.MOVE, FileOperationKind.COPY, FileOperationKind.MKDIR, FileOperationKind.REMOVE].includes(spec.kind))
        throw new Error(t`This file operation is not supported`);
      const scope = spec.destination ?? spec.sources[0];
      if (!scope) throw new Error(t`Choose files or a destination first`);
      if (spec.sources.some((source) => !sameScope(source, scope))) throw new Error(t`Choose files and a destination in the same source`);
      await execute(
        spec.kind,
        () =>
          spec.kind === FileOperationKind.MKDIR
            ? filesCli.mkdir({ destination: spec.destination, name: spec.name, dryrun: false })
            : spec.kind === FileOperationKind.COPY
              ? filesCli.copy({ sources: spec.sources, destination: spec.destination, name: spec.name, dryrun: false })
              : spec.kind === FileOperationKind.MOVE
                ? filesCli.move({ sources: spec.sources, destination: spec.destination, name: spec.name, dryrun: false, mergeFiles })
                : filesCli.remove({ sources: spec.sources, dryrun: false, permanent }),
        spec.kind === FileOperationKind.MOVE && spec.sources.length === 1 && !!spec.name,
      );
    },
    [execute],
  );
  const startKeep = useCallback((request: KeepIdenticalRequest) => execute(FileOperationKind.REMOVE, () => filesCli.keepIdentical(request)), [execute]);

  const paste = useCallback(
    async (destination: FileOperationRef) => {
      if (!clipboard?.files.length) throw new Error(t`Cut or copy files first`);
      await start(FileOperationSpec.create({ kind: clipboard.kind, sources: clipboard.files.map(fileOperationReference), destination }));
      if (clipboard.kind === FileOperationKind.MOVE) setClipboard(undefined);
    },
    [clipboard, start],
  );
  return { clipboard, setClipboard, start, startKeep, paste };
};

export type FileOperations = ReturnType<typeof useFileOperations>;
