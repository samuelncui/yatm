import { t } from "@lingui/core/macro";
import { IntlShape } from "react-intl";
import { Nullable } from "tsdef";

import { filesize } from "filesize";
import { I18nConfig, FileData, defaultFormatters } from "@samuelncui/chonky";
import { toast } from "react-toastify";
import { chonkyMessages, currentLocale } from "@/i18n";
import { RpcError } from "@protobuf-ts/runtime-rpc";

export const errorMessage = (error: unknown, fallback: string): string => {
  if (!(error instanceof Error)) return fallback;
  // The installed gRPC-Web transport retains percent-encoded grpc-message text.
  if (!(error instanceof RpcError)) return error.message;
  try {
    return decodeURIComponent(error.message);
  } catch {
    return error.message;
  }
};

export const runUIAction = (action: () => Promise<unknown>, fallback: string): void => {
  void action().catch((error: unknown) => toast.error(errorMessage(error, fallback)));
};

/** Facts about one thing in one line, separated the way the language does; an empty one is left out. */
export const joinFacts = (facts: (string | false | undefined)[]): string => facts.filter(Boolean).join(t({ message: ", ", context: "Between two facts" }));

/** A name with a remark on it in parentheses, or the name alone. */
export const withRemark = (name: string, remark: string | false | undefined): string => (remark ? t`${name} (${remark})` : name);

export const formatFilesize = (size: number | bigint): string =>
  filesize(size, {
    base: 2,
    standard: "jedec",
  });

// Chonky reads locale and messages when a browser renders; the interface remounts on a language change.
export const chonkyI18n: I18nConfig = {
  get locale() {
    return currentLocale();
  },
  get messages() {
    return chonkyMessages();
  },
  formatters: {
    ...defaultFormatters,
    formatFileSize: (_intl: IntlShape, file: Nullable<FileData>): Nullable<string> => {
      if (!file || typeof file.size !== "number") return null;
      return formatFilesize(file.size);
    },
  },
};
