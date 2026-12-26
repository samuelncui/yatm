import { t } from "@lingui/core/macro";

import { MediaKind } from "@/entity";

// A kind that is not recorded or not known reads as a Volume.
const kindLabels: Record<MediaKind, () => string> = {
  [MediaKind.UNSPECIFIED]: () => t`Volume`,
  [MediaKind.TAPE]: () => t`Tape`,
  [MediaKind.VOLUME]: () => t`Volume`,
  [MediaKind.DISC]: () => t`Disc`,
};

/** The user-facing name of a Media kind. */
export function mediaKindLabel(kind: MediaKind): string {
  return (kindLabels[kind] ?? kindLabels[MediaKind.UNSPECIFIED])();
}
