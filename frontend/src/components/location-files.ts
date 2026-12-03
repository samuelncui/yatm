import type { FileData } from "@samuelncui/chonky";
import { FileSelection, FileScope, LocationEntryRef, type Location } from "@/entity";
import { filesPage, locationDirectoryReference } from "@/components/files-browser";

export const locationDirectoryID = (path: string) => `location:${path}`;
export const locationPath = (id: string) => (id.startsWith("location:") ? id.slice("location:".length) : "");

export function locatedFile(file: FileData, locationId: bigint, path: string, reference?: LocationEntryRef): FileData {
  const name = path.replace(/\/$/, "").split("/").at(-1) ?? path;
  return {
    ...file,
    name,
    isHidden: name.startsWith("."),
    draggable: !!reference,
    droppable: !!reference && !!file.isDir && file.droppable !== false,
    openable: true,
    selectable: true,
    physicalPath: path,
    physicalLocationID: String(locationId),
    locationReference: reference,
    originSelection: FileSelection.create({
      target: { oneofKind: "location", location: { locationId, path } },
      scope: FileScope.ALL,
    }),
  };
}

export function associatedLibraryFileID(file: FileData): string | undefined {
  return typeof file.libraryFileID === "bigint" ? String(file.libraryFileID) : undefined;
}

export function fileLocationReference(file: FileData): LocationEntryRef {
  if (!LocationEntryRef.is(file.locationReference)) throw new Error("File observation is missing. Refresh this folder.");
  return LocationEntryRef.clone(file.locationReference);
}

// Share identical in-flight reads, without retaining completed live observations.
const pendingPages = new Map<string, ReturnType<typeof readLocationFilePage>>();

export function locationFilePage(id: string, path: string, cursor = "", nameFilter = "") {
  const parentPath = path ? path.replace(/\/$/, "") + "/" : "";
  const key = JSON.stringify([id, parentPath, cursor, nameFilter]);
  const pending = pendingPages.get(key);
  if (pending) return pending;
  const request = readLocationFilePage(id, parentPath, cursor, nameFilter).finally(() => pendingPages.delete(key));
  pendingPages.set(key, request);
  return request;
}

async function readLocationFilePage(id: string, parentPath: string, cursor: string, nameFilter: string) {
  const reply = await filesPage(locationDirectoryReference(id, parentPath.replace(/\/$/, "")), FileScope.ALL, cursor, nameFilter);
  return { files: reply.files, nextCursor: reply.nextCursor, breadcrumbs: reply.breadcrumbs };
}

export function locationBreadcrumbs(location: Pick<Location, "id" | "name">, path: string): FileData[] {
  const names = path.split("/").filter(Boolean);
  const paths = ["", ...names.map((_, index) => names.slice(0, index + 1).join("/"))];
  return paths.map((path, index) => ({
    id: locationDirectoryID(path),
    name: index ? names[index - 1] : location.name,
    isDir: true,
    draggable: false,
    droppable: false,
    physicalLocationID: String(location.id),
    physicalPath: path,
  }));
}

export function selectionForFile(file: FileData, scope: FileScope): FileSelection {
  if (file.originSelection !== undefined) {
    if (!FileSelection.is(file.originSelection)) throw new Error("File has an invalid selection. Refresh this folder.");
    return FileSelection.clone(file.originSelection);
  }
  if (file.physicalLocationID !== undefined) throw new Error("File has no live selection. Refresh this folder.");
  if (typeof file.libraryFileID !== "bigint") throw new Error("File has no Library file. Refresh this folder.");
  return FileSelection.create({ target: { oneofKind: "library", library: { fileId: file.libraryFileID } }, scope });
}
