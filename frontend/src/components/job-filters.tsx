import { t } from "@lingui/core/macro";
import { Button, MenuItem, TextField } from "@mui/material";
import { useSearchParams } from "react-router";
import { JobKind, type JobFilter } from "@/entity";
import { jobLabel } from "@/components/job-progress";

export const jobKinds = [JobKind.ARCHIVE, JobKind.RESTORE, JobKind.SCAN, JobKind.CALIBRATION];
export function jobFilterFromParams(params: URLSearchParams): JobFilter {
  const kind = Number(params.get("kind"));
  return {
    ...(params.has("kind") && jobKinds.includes(kind) ? { kind } : {}),
  };
}
export const JobFilters = () => {
  const [params, setParams] = useSearchParams();
  const filter = jobFilterFromParams(params);
  const change = (key: string, value: string) => {
    const next = new URLSearchParams(params);
    next.delete(key);
    if (value) next.set(key, value);
    setParams(next);
  };
  return (
    <div className="job-filters">
      <TextField
        className="job-filter"
        select
        size="small"
        label={t`Job type`}
        slotProps={{ inputLabel: { shrink: true }, select: { displayEmpty: true } }}
        value={filter.kind ?? ""}
        onChange={(event) => change("kind", event.target.value)}
      >
        <MenuItem value="">{t`All types`}</MenuItem>
        {jobKinds.map((kind) => (
          <MenuItem key={kind} value={kind}>
            {jobLabel(kind)}
          </MenuItem>
        ))}
      </TextField>
      {filter.kind !== undefined && <Button onClick={() => setParams({})}>{t`Clear`}</Button>}
    </div>
  );
};
