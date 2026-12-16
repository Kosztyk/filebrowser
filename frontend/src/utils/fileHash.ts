export class FileMismatchError extends Error {}
export function fileHash(
  file: Blob,
  length = file.size,
  signal?: AbortSignal,
  progress: (bytes: number) => void = () => {}
): Promise<string> {
  return new Promise((resolve, reject) => {
    const worker = new Worker(new URL("../workers/hash.ts", import.meta.url), {
      type: "module",
    });
    const finish = () => {
      worker.terminate();
      signal?.removeEventListener("abort", abort);
    };
    const abort = () => {
      finish();
      reject(new DOMException("Paused", "AbortError"));
    };
    worker.onmessage = (event) => {
      if (event.data.sha256) {
        finish();
        resolve(event.data.sha256);
      } else if (event.data.error) {
        finish();
        reject(new Error(event.data.error));
      } else progress(event.data.loaded);
    };
    worker.onerror = (event) => {
      finish();
      reject(new Error(event.message));
    };
    signal?.addEventListener("abort", abort, { once: true });
    if (signal?.aborted) abort();
    else worker.postMessage({ file, length });
  });
}
