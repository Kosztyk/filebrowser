import { useLayoutStore } from "@/stores/layout";
import { useUploadStore } from "@/stores/upload";
import url from "@/utils/url";
import { files as api } from "@/api";
import { productSend } from "@/api/product";
import { removePrefix } from "@/api/utils";

// Compare unencoded names. Only a folder upload has a relative subpath.
function conflictKey(item: UploadEntry): string {
  return (item.fullPath || item.name).replace(/^\/+/, "");
}

function decodePath(path: string): string {
  return path
    .split("/")
    .map((segment) => {
      try {
        return decodeURIComponent(segment);
      } catch {
        return segment;
      }
    })
    .join("/");
}

// Uploads use exact-path batches with version checks. Copy and move only
// need the direct children of the destination, including directories.
export async function checkConflict(
  files: UploadList,
  basePath: string,
  includeDirectories = false
): Promise<ConflictingResource[]> {
  if (files.length === 0) return [];

  if (!includeDirectories) {
    const conflicts: ConflictingResource[] = [];
    const root = decodePath(removePrefix(basePath)).replace(/\/+$/, "");
    for (let start = 0; start < files.length; start += 200) {
      const batch = files
        .slice(start, start + 200)
        .map((entry, index) => ({ entry, index: start + index }))
        .filter(({ entry }) => !entry.isDir);
      if (!batch.length) continue;
      const contexts = await productSend<any[]>("conflicts/", {
        paths: batch.map(({ entry }) => root + "/" + conflictKey(entry)),
      });
      if (!contexts || contexts.length !== batch.length)
        throw new Error("Incomplete destination check. Please try again.");
      for (let n = 0; n < batch.length; n++) {
        const { entry, index } = batch[n],
          server = contexts[n];
        if (!server?.version)
          throw new Error("Missing file version. Please try again.");
        entry.expectedVersion = server.version;
        if (!server.exists || server.isDir) continue;
        conflicts.push({
          index,
          name: server.path,
          origin: { lastModified: entry.file?.lastModified, size: entry.size },
          dest: { lastModified: server.modified, size: server.size },
          checked: ["origin"],
          isSmallerOnServer: entry.size > server.size,
          entry,
          version: server.version,
          historyCount: server.historyCount,
        });
      }
    }
    return conflicts;
  }
  const destination = await api.fetch(basePath);
  const serverMap = new Map(
    (destination.items ?? []).map((item) => [item.name, item])
  );
  const conflicts: ConflictingResource[] = [];
  files.forEach((file, index) => {
    const server = serverMap.get(conflictKey(file));
    if (!server) return;

    conflicts.push({
      index,
      name: server.path.replace(/\\/g, "/"),
      origin: {
        lastModified: file.file?.lastModified ?? file.modified,
        size: file.size,
      },
      dest: { lastModified: server.modified, size: server.size },
      checked: ["origin"],
      isSmallerOnServer: file.size > server.size,
    });
  });

  return conflicts;
}

export function scanFiles(dt: DataTransfer): Promise<UploadList> {
  return new Promise((resolve, reject) => {
    // Hold a reference while scheduling the top-level entries. Some entry APIs
    // invoke callbacks immediately, and an empty/unsupported drop must settle too.
    let reading = 1;
    const contents: UploadList = [];

    const addFile = (file: File) =>
      contents.push({
        file,
        name: file.name,
        size: file.size,
        isDir: false,
        fullPath: file.name,
      });
    if (dt.items?.length) {
      for (let i = 0; i < dt.items.length; i++) {
        const item = dt.items[i];
        if (item.kind !== "file") continue;
        const entry =
          typeof item.webkitGetAsEntry === "function"
            ? item.webkitGetAsEntry()
            : null;
        if (entry) readEntry(entry);
        else {
          const file = item.getAsFile();
          if (file) addFile(file);
        }
      }
    } else {
      Array.from(dt.files).forEach(addFile);
    }
    if (--reading === 0) resolve(contents);

    function readEntry(entry: FileSystemEntry, directory = ""): void {
      if (entry.isFile) {
        reading++;
        (entry as FileSystemFileEntry).file((file) => {
          reading--;

          contents.push({
            file,
            name: file.name,
            size: file.size,
            isDir: false,
            fullPath: `${directory}${file.name}`,
          });

          if (reading === 0) {
            resolve(contents);
          }
        }, reject);
      } else if (entry.isDirectory) {
        const dir = {
          isDir: true,
          size: 0,
          fullPath: `${directory}${entry.name}`,
          name: entry.name,
        };

        contents.push(dir);

        readReaderContent(
          (entry as FileSystemDirectoryEntry).createReader(),
          `${directory}${entry.name}`
        );
      }
    }

    function readReaderContent(
      reader: FileSystemDirectoryReader,
      directory: string
    ): void {
      reading++;

      reader.readEntries((entries) => {
        reading--;
        if (entries.length > 0) {
          const dirWithSlash = directory.endsWith("/")
            ? directory
            : `${directory}/`;
          for (const entry of entries) {
            readEntry(entry, dirWithSlash);
          }

          readReaderContent(reader, dirWithSlash);
        }

        if (reading === 0) {
          resolve(contents);
        }
      }, reject);
    }
  });
}

function detectType(mimetype: string): ResourceType {
  if (mimetype.startsWith("video")) return "video";
  if (mimetype.startsWith("audio")) return "audio";
  if (mimetype.startsWith("image")) return "image";
  if (mimetype.startsWith("pdf")) return "pdf";
  if (mimetype.startsWith("text")) return "text";
  return "blob";
}

export function handleFiles(
  files: UploadList,
  base: string,
  overwrite = false
) {
  const uploadStore = useUploadStore();
  const layoutStore = useLayoutStore();

  layoutStore.closeHovers();

  for (const file of files) {
    let path = base;

    if (file.fullPath !== undefined) {
      path += url.encodePath(file.fullPath);
    } else {
      path += url.encodeRFC5987ValueChars(file.name);
    }

    if (file.isDir) {
      path += "/";
    }

    const type = file.isDir ? "dir" : detectType((file.file as File).type);

    uploadStore.upload(
      path,
      file.name,
      file.file ?? null,
      file.overwrite || overwrite,
      type,
      { expectedVersion: file.expectedVersion, keepBoth: file.keepBoth }
    );
  }
}
