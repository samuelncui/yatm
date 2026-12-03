import { t } from "@lingui/core/macro";
import { useCallback, useState } from "react";
import MenuItem from "@mui/material/MenuItem";
import TextField from "@mui/material/TextField";

import type { ScriptGroup } from "@/entity";

/**
 * The Script group a Volume operation uses, shown and submitted alike: the user's choice (`initial`
 * restores a recreated Job's), else the group recommended for the Hard disk, else the only configured
 * group; empty when none applies.
 */
export const useScriptGroup = (groups: ScriptGroup[], recommended = "", initial = "") => {
  const [chosen, setChosen] = useState(initial);
  const value = chosen || recommended || (groups.length === 1 ? groups[0].name : "");
  const choose = useCallback((name: string) => setChosen(name), []);
  const reset = useCallback(() => setChosen(""), []);
  return { value, choose, reset };
};

export type ScriptGroupChoice = ReturnType<typeof useScriptGroup>;

export const ScriptGroupSelect = ({
  groups,
  value,
  disabled,
  margin = "normal",
  onChange,
}: {
  groups: ScriptGroup[];
  value: string;
  disabled?: boolean;
  margin?: "none" | "normal";
  onChange: (name: string) => void;
}) => (
  <TextField
    select
    required
    margin={margin}
    fullWidth
    label={t`Script group`}
    value={groups.some((group) => group.name === value) ? value : ""}
    disabled={disabled || !groups.length}
    onChange={(event) => onChange(event.target.value)}
  >
    {groups.map((group) => (
      <MenuItem key={group.name} value={group.name}>
        {group.types.length ? `${group.name} · ${group.types.join(", ")}` : group.name}
      </MenuItem>
    ))}
  </TextField>
);
