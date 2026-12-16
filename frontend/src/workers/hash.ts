import { sha256 } from "@noble/hashes/sha2.js";
self.onmessage = async (
  event: MessageEvent<{ file: Blob; length: number }>
) => {
  try {
    const { file, length } = event.data;
    const hash = sha256.create();
    for (let offset = 0; offset < length; offset += 4 * 1024 * 1024) {
      hash.update(
        new Uint8Array(
          await file
            .slice(offset, Math.min(length, offset + 4 * 1024 * 1024))
            .arrayBuffer()
        )
      );
      self.postMessage({ loaded: Math.min(length, offset + 4 * 1024 * 1024) });
    }
    self.postMessage({
      sha256: Array.from(hash.digest(), (n) =>
        n.toString(16).padStart(2, "0")
      ).join(""),
    });
  } catch (e) {
    self.postMessage({ error: String(e) });
  }
};
