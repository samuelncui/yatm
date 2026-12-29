import { t } from "@lingui/core/macro";
import { ltoFormats } from "@/entity";

/** The label of a density code; a code that is no LTO format shows as the code alone. */
export const densityLabel = (code?: number): string => {
  if (code === undefined) return t`Unknown density`;
  const hex = `0x${code.toString(16).toUpperCase().padStart(2, "0")}`;
  const name = ltoFormats.get(code)?.name;
  return name ? `${hex} ${name}` : hex;
};

/** The LTO generation of a density code, or the code of a density that is no LTO format. */
export const generationLabel = (code?: number): string => ltoFormats.get(code ?? -1)?.name ?? densityLabel(code);
