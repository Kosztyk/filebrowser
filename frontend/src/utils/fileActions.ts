import { checkConflict, handleFiles } from "@/utils/upload";
import buttons from "@/utils/buttons";

type Dialog = { showHover(prompt: PopupProps): void; closeHovers(): void };
type Kind = "upload" | "copy" | "move";
type Entry = UploadEntry & { rename?: boolean };
type Action<T> = (entries: T[]) => unknown;

const folder = (path: string) => (path.endsWith("/") ? path : path + "/");

export function selectedItems(
  items: ResourceItem[],
  selected: number[],
  destination: string,
  rename = false
) {
  return selected.map((index) => {
    const { url, name, size, isDir, modified } = items[index];
    return {
      from: url,
      to: folder(destination) + encodeURIComponent(name),
      name,
      size,
      isDir,
      modified,
      overwrite: false,
      rename,
    };
  });
}

// Keep indexes tied to the original batch even when the dialog sorts its rows.
// Missing or ambiguous decisions never grant permission to replace a file.
export function resolveEntries<T extends Entry>(
  entries: T[],
  conflicts: ConflictingResource[],
  choices: ConflictingResource[],
  kind: Kind
) {
  const affected = new Set(conflicts.map((item) => item.index));
  const decisions = new Map(choices.map((item) => [item.index, item]));
  return entries.filter((entry, index) => {
    if (!affected.has(index)) return true;
    const decision = decisions.get(index);
    if (!decision?.checked.includes("origin")) return false;
    const both = decision.checked.includes("dest");
    if (decision.checked.length !== (both ? 2 : 1)) return false;
    entry.overwrite = !both;
    if (kind === "upload") {
      entry.keepBoth = both;
      if (decision.version) entry.expectedVersion = decision.version;
    } else {
      entry.rename = both;
    }
    return true;
  });
}

export async function runFileAction<T extends Entry>(
  kind: Kind,
  entries: T[],
  destination: string,
  dialog: Dialog,
  submit: Action<T>,
  showError: IToastError
) {
  if (!entries.length) return;
  const uploading = kind === "upload";
  if (uploading) buttons.loading("upload");
  const failed = (error: unknown) => {
    if (uploading) buttons.done("upload");
    showError(error instanceof Error ? error : String(error));
  };
  try {
    const conflict = uploading
      ? await checkConflict(entries, destination)
      : await checkConflict(entries, destination, true);
    if (!conflict.length) {
      await submit(entries);
      return;
    }
    if (uploading) buttons.done("upload");
    let resolved = false;
    dialog.showHover({
      prompt: "resolve-conflict",
      props: {
        conflict,
        ...(uploading
          ? { isUploadAction: true }
          : kind === "move"
            ? { files: entries }
            : {}),
      },
      confirm: async (event: Event, choices: ConflictingResource[]) => {
        event.preventDefault();
        if (resolved) return;
        resolved = true;
        dialog.closeHovers();
        try {
          const selected = resolveEntries(entries, conflict, choices, kind);
          if (selected.length) await submit(selected);
        } catch (error) {
          failed(error);
        }
      },
    });
  } catch (error) {
    failed(error);
  }
}

export function uploadEntries(
  entries: UploadList,
  destination: string,
  dialog: Dialog,
  showError: IToastError,
  onQueued?: (first: UploadEntry) => void
) {
  const path = folder(destination);
  return runFileAction(
    "upload",
    entries,
    path,
    dialog,
    (selected) => {
      handleFiles(selected, path);
      onQueued?.(selected[0]);
    },
    showError
  );
}

export function uploadSelection(
  event: Event,
  destination: string,
  dialog: Dialog,
  showError: IToastError
) {
  const input = (event.currentTarget ??
    event.target) as HTMLInputElement | null;
  if (!input?.files?.length) return;
  const entries = Array.from(input.files, (file) => ({
    file,
    name: file.name,
    size: file.size,
    isDir: false,
    fullPath: file.webkitRelativePath || undefined,
  }));
  // The dialog can be cancelled or skip all entries. Allow selecting the same file again.
  input.value = "";
  return uploadEntries(entries, destination, dialog, showError);
}
