import { t } from "@lingui/core/macro";
import { useCallback, useEffect, useRef, useState } from "react";
import { mediaCli } from "@/api";
import { DeviceKind, type DeviceSummary, type ScriptGroup } from "@/entity";
import { errorMessage } from "@/tools";

/**
 * One consumer's device list. It is Tape-only by default; `"all"` adds Disc devices (Settings),
 * `"disc"` lists Disc devices alone (reading a Disc) and `"volume"` lists Hard disks alone (inspecting a Volume) and `"media"` lists all three kinds (a Media Scan). `scriptGroups` are the configured Script groups. Availability stays unknown (`null`) until a read succeeds;
 * a newer read, `reset` or unmount supersedes older replies, which then resolve to `null`.
 */
export function useTapeDevices(failure?: string, kinds: "tape" | "disc" | "volume" | "all" | "media" = "tape") {
  const [devices, setDevices] = useState<DeviceSummary[] | null>(null);
  const [scriptGroups, setScriptGroups] = useState<ScriptGroup[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");
  const sequence = useRef(0);
  useEffect(() => {
    const current = sequence;
    return () => {
      current.current++;
    };
  }, []);

  // `load` reports a failure in `error`; `refresh` keeps the last error until a read succeeds and
  // rejects so the refreshing control reports its own failure.
  const read = useCallback(
    async (report: boolean) => {
      const current = ++sequence.current;
      setLoading(true);
      if (report) setError("");
      try {
        const reply = await mediaCli.listDevices({}).response;
        if (current !== sequence.current) return null;
        const listed = reply.devices.filter((value) => {
          switch (value.kind) {
            case DeviceKind.TAPE:
              return kinds === "tape" || kinds === "all" || kinds === "media";
            case DeviceKind.DISC:
              return kinds === "disc" || kinds === "all" || kinds === "media";
            case DeviceKind.VOLUME:
              return kinds === "volume" || kinds === "media";
            default:
              return false;
          }
        });
        setDevices(listed);
        setScriptGroups(reply.scriptGroups);
        setError("");
        return listed;
      } catch (reason) {
        if (current !== sequence.current) return null;
        if (!report) throw reason;
        setError(
          errorMessage(
            reason,
            failure ?? (kinds === "disc" ? t`Could not load Disc devices` : kinds === "volume" ? t`Could not load Hard disks` : t`Could not load Tape devices`),
          ),
        );
        return null;
      } finally {
        if (current === sequence.current) setLoading(false);
      }
    },
    [failure, kinds],
  );
  const load = useCallback(() => read(true), [read]);
  const refresh = useCallback(() => read(false), [read]);
  const reset = useCallback(() => {
    sequence.current++;
    setDevices(null);
    setScriptGroups([]);
    setLoading(false);
    setError("");
  }, []);

  return { devices, scriptGroups, loading, error, load, refresh, reset };
}

export type TapeDevices = ReturnType<typeof useTapeDevices>;
