import { t } from "@lingui/core/macro";
import { ActionRow } from "@/components/action-row";
import { useState } from "react";

import Button from "@mui/material/Button";

import { MediaKind } from "@/entity";
import { MediaInspectResult, useMediaInspect } from "@/components/media-inspect";
import { useScriptGroup } from "@/components/script-group-select";
import { diskUsable } from "@/components/tape-device-choice";
import type { TapeDevices } from "@/components/use-tape-devices";

/**
 * The Hard disk a Volume operation chooses from `disks`: picking one resets the Script group and
 * inspects the disk, and a refresh that no longer lists it as usable drops the choice. `onSelect`
 * runs on every pick, including the drop.
 */
export function useHardDiskChoice(disks: TapeDevices, onSelect?: () => void) {
  const inspection = useMediaInspect();
  const scriptGroup = useScriptGroup(disks.scriptGroups, inspection.reply?.recommendedScriptGroup);
  const [device, setDevice] = useState("");
  const { inspect, reset: resetInspection } = inspection;
  const { reset: resetScriptGroup } = scriptGroup;
  const select = (value: string) => {
    setDevice(value);
    resetScriptGroup();
    resetInspection();
    onSelect?.();
    if (value) void inspect(MediaKind.VOLUME, value);
  };
  const refresh = async () => {
    const listed = await disks.refresh();
    if (listed && !listed.some((value) => value.device === device && diskUsable(value))) select("");
  };
  const reset = () => {
    disks.reset();
    setDevice("");
    resetScriptGroup();
    resetInspection();
  };
  const retry = () => void inspect(MediaKind.VOLUME, device);
  return { device, inspection, scriptGroup, select, refresh, reset, retry };
}

export type HardDiskChoice = ReturnType<typeof useHardDiskChoice>;

/** The chosen Hard disk's inspection, with a Retry when it failed. */
export const HardDiskInspection = ({ choice, disabled }: { choice: Pick<HardDiskChoice, "inspection" | "retry">; disabled?: boolean }) => (
  <>
    <MediaInspectResult {...choice.inspection} />
    {choice.inspection.error && (
      <ActionRow>
        <Button disabled={disabled} onClick={choice.retry}>
          {t`Retry`}
        </Button>
      </ActionRow>
    )}
  </>
);
