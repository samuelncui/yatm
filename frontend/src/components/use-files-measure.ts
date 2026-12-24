import { t } from "@lingui/core/macro";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import type { FileArray } from "@samuelncui/chonky";
import { filesCli } from "@/api";
import { type FileOperationRef, type FilesMeasurement, type MeasureFilesRequest } from "@/entity";
import { errorMessage } from "@/tools";

export function measurementKey(reference?: FileOperationRef): string {
  const target = reference?.target;
  if (target?.oneofKind === "fileId") return `library:${target.fileId}`;
  if (target?.oneofKind === "location") return `location:${target.location.locationId}:${target.location.path}`;
  return "";
}

// A publication copies every size and maps every row, so the items that arrive within this time share one.
const publishDelayMs = 250;

export type MeasurementState = { running: boolean; summary?: FilesMeasurement; error?: string };

/** Explicit measurement has its own cancellable lifetime, independent of list pagination. */
export function useFilesMeasure(files: FileArray) {
  const [state, setState] = useState<MeasurementState>({ running: false });
  const [sizes, setSizes] = useState<Record<string, FilesMeasurement>>({});
  const active = useRef<AbortController | undefined>(undefined);

  const invalidate = useCallback(() => {
    active.current?.abort();
    active.current = undefined;
    setState({ running: false });
    setSizes({});
  }, []);

  const cancel = useCallback(() => {
    active.current?.abort();
    active.current = undefined;
    setState({ running: false, error: t`Calculation canceled` });
    setSizes({});
  }, []);

  const start = useCallback(async (request: MeasureFilesRequest) => {
    active.current?.abort();
    const controller = new AbortController();
    active.current = controller;
    setSizes({});
    setState({ running: true });
    const received: Record<string, FilesMeasurement> = {};
    let pendingPublication: ReturnType<typeof setTimeout> | undefined;
    const publish = () => {
      pendingPublication = undefined;
      if (active.current === controller) setSizes({ ...received });
    };
    try {
      let summary: FilesMeasurement | undefined;
      const call = filesCli.measure(request, { abort: controller.signal });
      for await (const update of call.responses) {
        if (active.current !== controller || controller.signal.aborted) return;
        if (update.result.oneofKind === "summary") {
          summary = update.result.summary;
        } else if (update.result.oneofKind === "item") {
          const item = update.result.item;
          const key = measurementKey(item.reference);
          // Keep every directory child: rows paged in later reuse this measurement.
          if (!key) continue;
          received[key] = item;
          pendingPublication ??= setTimeout(publish, publishDelayMs);
        }
      }
      if (active.current !== controller || controller.signal.aborted) return;
      if (!summary) throw new Error(t`Calculation ended before its final result`);
      setState({ running: false, summary });
    } catch (error) {
      if (active.current !== controller || controller.signal.aborted) return;
      setState({ running: false, error: errorMessage(error, t`Could not calculate data usage`) });
    } finally {
      // Whatever ended the stream, the items still waiting are shown.
      clearTimeout(pendingPublication);
      publish();
      if (active.current === controller) active.current = undefined;
    }
  }, []);

  useEffect(() => () => active.current?.abort(), []);
  const measuredFiles = useMemo(
    () =>
      files.map((file) => {
        if (!file) return file;
        const result = sizes[measurementKey(file.operationReference as FileOperationRef | undefined)];
        return result?.complete ? { ...file, size: Number(result.knownBytes) } : file;
      }),
    [files, sizes],
  );
  return { state, files: measuredFiles, start, cancel, invalidate };
}
