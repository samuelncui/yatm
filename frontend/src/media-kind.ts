import { t } from "@lingui/core/macro";

import { MediaKind } from "@/entity";

/** The user-facing name of a Media kind. */
export function mediaKindLabel(kind: MediaKind): string {
  switch (kind) {
    case MediaKind.TAPE:
      return t`Tape`;
    case MediaKind.DISC:
      return t`Disc`;
    default:
      return t`Volume`;
  }
}
