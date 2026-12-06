import { t } from "@lingui/core/macro";
import { useCallback, useRef } from "react";
import { toast } from "react-toastify";
import { filesCli } from "@/api";
import type { ImportPositionsRequest } from "@/entity";
import { errorMessage } from "@/tools";

/**
 * Adds Media content to the Library directly: each copy goes to Unforged/<Media identity>, a File
 * already at that path takes it as a version, and adding the same Media again creates nothing new.
 * The server finishes an accepted write even if the page goes away, so the call has no abort signal.
 * One admission runs at a time; a second request while one is pending only says so.
 */
export const useLibraryAdmission = () => {
  const running = useRef(false);
  return useCallback(async (request: ImportPositionsRequest, identity: string) => {
    if (running.current) {
      toast.info(t`Already adding to Library…`);
      return;
    }
    running.current = true;
    const pending = toast.info(t`Adding to Library…`, { autoClose: false, closeButton: false, closeOnClick: false, draggable: false });
    try {
      const reply = await filesCli.importPositions(request).response;
      if (reply.fileCount + reply.mergedCount === 0n) {
        toast.info(t`Nothing to add: the selection has no recorded content.`);
        return;
      }
      const folder = `Unforged/${identity}`;
      toast.success(t`Added to Library in ${folder}`);
    } catch (failure) {
      toast.error(errorMessage(failure, t`Could not add these records`));
    } finally {
      toast.dismiss(pending);
      running.current = false;
    }
  }, []);
};
