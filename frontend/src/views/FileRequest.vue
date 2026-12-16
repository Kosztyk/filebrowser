<template>
  <main class="request-page">
    <section class="workspace">
      <div class="workspace-heading">
        <div>
          <h1>{{ request?.title || "File request" }}</h1>
          <p>Send files securely to this inbox</p>
        </div>
        <i class="material-icons request-symbol" aria-hidden="true">inbox</i>
      </div>
      <p role="alert" v-if="error" class="error">{{ error }}</p>
      <section class="panel" v-if="request">
        <p>
          This link accepts uploads only. Submitted files cannot be browsed or
          downloaded here.
        </p>
        <div class="numbers">
          <div>
            <small>Available capacity</small
            ><strong>{{ filesize(request.remainingBytes) }}</strong>
          </div>
          <div>
            <small>Maximum file</small
            ><strong>{{ filesize(request.maxFileBytes) }}</strong>
          </div>
          <div>
            <small>Remaining files</small
            ><strong>{{ request.remainingFiles }}</strong>
          </div>
        </div>
        <p>
          Expires {{ localDate(request.expires)
          }}<span v-if="request.allowedExtensions.length">
            · Accepted types {{ request.allowedExtensions.join(", ") }}</span
          >
        </p>
        <div class="toolbar">
          <label class="file-choice"
            >Choose files<input
              type="file"
              multiple
              :accept="request.allowedExtensions.join(',')"
              @change="choose" /></label
          ><label class="file-choice"
            >Choose folder<input
              type="file"
              multiple
              webkitdirectory
              @change="choose" /></label
          ><button @click="batchPause">Pause all</button
          ><button @click="retryFailed">Retry failed only</button>
        </div>
        <p class="muted">
          Keep this page open while sending. If interrupted, reopen this same
          link and reselect each original file; received bytes will be verified
          before continuing.
        </p>
      </section>
      <section class="panel" v-if="rows.length">
        <h2>Your submissions on this browser</h2>
        <article class="item" v-for="row in rows" :key="row.id">
          <div class="row-head">
            <h3>{{ row.name }}</h3>
            <span
              class="badge"
              :class="{
                good: row.status === 'ready',
                bad: ['failed', 'infected', 'rejected'].includes(row.status),
              }"
              >{{ row.status.replaceAll("_", " ") }}</span
            >
          </div>
          <progress
            :value="row.offset"
            :max="row.length || 1"
            :aria-label="row.name"
          />
          <div class="row-head">
            <small
              >{{ filesize(row.offset) }} / {{ filesize(row.length) }}</small
            ><small v-if="row.speed"
              >{{ filesize(row.speed) }}/s ·
              {{ Math.ceil((row.length - row.offset) / row.speed / 60) }} min
              remaining</small
            >
          </div>
          <p v-if="row.message">{{ row.message }}</p>
          <div class="toolbar">
            <button v-if="active.has(row.id)" @click="pause(row)">Pause</button
            ><button v-else-if="canResume(row) && row.file" @click="run(row)">
              Resume</button
            ><label class="file-choice" v-else-if="canResume(row)"
              >Reselect original<input
                type="file"
                @change="reselect(row, $event)"
                :aria-label="'Reselect ' + row.name" /></label
            ><button
              v-if="row.canRetry && row.status === 'failed'"
              @click="retry(row)"
            >
              Retry processing</button
            ><button
              class="danger"
              v-if="
                !['ready', 'cancelled', 'expired', 'rejected'].includes(
                  row.status
                )
              "
              @click="cancel(row)"
            >
              Cancel</button
            ><button
              v-if="
                ['ready', 'cancelled', 'expired', 'rejected'].includes(
                  row.status
                )
              "
              @click="forget(row)"
            >
              Clear
            </button>
          </div>
        </article>
      </section>
      <p class="muted">File Browser · Upload-only request</p>
    </section>
  </main>
</template>
<script setup lang="ts">
import { ref, onMounted, onBeforeUnmount } from "vue";
import { useRoute } from "vue-router";
import { baseURL } from "@/utils/constants";
import { operationID } from "@/utils/operationId";
import { filesize } from "@/utils";
import { localDate } from "@/api/product";
import { fileHash, FileMismatchError } from "@/utils/fileHash";
import "@/css/workspace.css";
type Row = {
  id: string;
  name: string;
  length: number;
  modified: number;
  offset: number;
  status: string;
  url?: string;
  message?: string;
  canRetry?: boolean;
  file?: File;
  speed?: number;
};
const route = useRoute(),
  cap = String(route.params.cap),
  endpoint = `${baseURL}/api/requests/public/${encodeURIComponent(cap)}`,
  storageKey = "filebrowser-request-" + cap,
  request = ref<any>(),
  rows = ref<Row[]>([]),
  error = ref(""),
  active = ref(new Set<string>()),
  controls = new Map<string, AbortController>();
let timer: number,
  closed = false;
const canResume = (r: Row) =>
  [
    "paused",
    "needs_file",
    "failed",
    "queued",
    "verifying",
    "uploading",
  ].includes(r.status) &&
  !r.canRetry &&
  r.offset < r.length;
function persist() {
  try {
    localStorage.setItem(
      storageKey,
      JSON.stringify(
        rows.value.map((entry) => {
          const row = { ...entry };
          delete row.file;
          delete row.speed;
          return row;
        })
      )
    );
  } catch {
    error.value =
      "Browser storage is unavailable. Keep this page open to retain these session links.";
  }
}
function trusted(url: string) {
  const u = new URL(url, location.origin);
  if (
    u.origin !== location.origin ||
    !u.pathname.startsWith(endpoint + "/uploads/") ||
    u.search ||
    u.hash
  )
    throw new Error("Unexpected upload location");
  return u.href;
}
function waitForRetry(ms: number, signal?: AbortSignal | null) {
  return new Promise<void>((resolve, reject) => {
    signal?.throwIfAborted();
    const timer = setTimeout(() => {
      signal?.removeEventListener("abort", cancel);
      resolve();
    }, ms);
    function cancel() {
      clearTimeout(timer);
      reject(signal?.reason);
    }
    signal?.addEventListener("abort", cancel, { once: true });
  });
}
async function call(
  url: string,
  opts: RequestInit = {},
  attempt = 0
): Promise<Response> {
  const r = await fetch(url, {
    ...opts,
    credentials: "omit",
    redirect: "error",
    referrerPolicy: "no-referrer",
    headers: { "Tus-Resumable": "1.0.0", ...opts.headers },
  });
  if (r.status === 429 && opts.method === "PATCH" && attempt < 5) {
    await r.body?.cancel();
    const seconds = Number(r.headers.get("Retry-After")) || 2 ** attempt;
    await waitForRetry(Math.min(60, Math.max(1, seconds)) * 1000, opts.signal);
    return call(url, opts, attempt + 1);
  }
  if (!r.ok)
    throw new Error(
      r.status === 410
        ? "This request or upload has expired or was revoked."
        : r.status === 507
          ? "This request or server has reached its capacity."
          : `Upload request failed (${r.status}).`
    );
  return r;
}
async function refresh(inspectSaved = false) {
  try {
    request.value = await (await call(endpoint)).json();
    for (const row of rows.value) {
      if (
        !row.url ||
        active.value.has(row.id) ||
        (!inspectSaved &&
          !["received", "scanning", "committing"].includes(row.status)) ||
        ["ready", "cancelled", "expired", "rejected"].includes(row.status)
      )
        continue;
      try {
        const info = await (await call(trusted(row.url))).json();
        update(row, info);
      } catch (e) {
        row.message = String(e);
        if (String(e).includes("expired")) row.status = "expired";
      }
    }
    persist();
  } catch (e) {
    error.value = String(e);
  }
}
function update(row: Row, info: ServerUpload) {
  row.offset = info.offset;
  row.status =
    ["uploading", "paused"].includes(info.status) && !row.file
      ? "needs_file"
      : info.status;
  row.message = info.message || info.scan?.message;
  row.canRetry = info.canRetry;
  if (
    ["ready", "cancelled", "expired", "rejected", "infected"].includes(
      info.status
    )
  )
    row.file = undefined;
}
async function run(row: Row) {
  if (active.value.has(row.id) || !row.file || closed) return;
  const stop = new AbortController();
  controls.set(row.id, stop);
  active.value.add(row.id);
  row.speed = 0;
  try {
    if (!row.url) {
      const metadata = `filename ${btoa(unescape(encodeURIComponent(row.name)))},modified ${btoa(String(row.modified))}`;
      const r = await call(endpoint + "/uploads", {
        method: "POST",
        headers: {
          "Upload-Length": String(row.length),
          "Upload-Metadata": metadata,
          "Idempotency-Key": row.id,
        },
        signal: stop.signal,
      });
      row.url = trusted(r.headers.get("Location") || "");
      persist();
    }
    const info: ServerUpload = await (
      await call(trusted(row.url), { signal: stop.signal })
    ).json();
    update(row, info);
    if (!["paused", "uploading"].includes(info.status)) {
      persist();
      return;
    }
    if (info.length !== row.length || info.offset > row.length)
      throw new FileMismatchError(
        "The file size does not match the saved upload."
      );
    if (info.offset > 0) {
      if (!info.prefixSha256)
        throw new FileMismatchError(
          "The server could not verify the saved upload. Refresh or restart this transfer."
        );
      row.status = "verifying";
      const digest = await fileHash(row.file, info.offset, stop.signal);
      if (digest !== info.prefixSha256)
        throw new FileMismatchError(
          "The selected file differs from the bytes already received. Reselect the original file."
        );
    }
    if (info.status === "paused")
      await call(trusted(row.url) + "/resume", {
        method: "POST",
        signal: stop.signal,
      });
    row.status = "uploading";
    let last = performance.now(),
      prior = row.offset;
    while (row.offset < row.length) {
      const end = Math.min(row.offset + 8 * 1024 * 1024, row.length);
      const r = await call(trusted(row.url), {
        method: "PATCH",
        headers: {
          "Content-Type": "application/offset+octet-stream",
          "Upload-Offset": String(row.offset),
        },
        body: row.file.slice(row.offset, end),
        signal: stop.signal,
      });
      if (Number(r.headers.get("Upload-Offset")) !== end)
        throw new Error(
          "Unexpected upload offset. Resume to verify the saved bytes."
        );
      row.offset = end;
      const now = performance.now();
      row.speed = ((row.offset - prior) * 1000) / (now - last);
      last = now;
      prior = row.offset;
      persist();
    }
    row.status = "received";
    persist();
    await refresh();
  } catch (e) {
    if (!stop.signal.aborted) {
      row.status = e instanceof FileMismatchError ? "needs_file" : "failed";
      if (e instanceof FileMismatchError) row.file = undefined;
      row.message = String(e);
    }
    persist();
  } finally {
    controls.delete(row.id);
    active.value.delete(row.id);
    row.speed = 0;
  }
}
async function pause(row: Row) {
  row.status = "paused";
  controls.get(row.id)?.abort();
  if (row.url) {
    try {
      const r = await call(trusted(row.url) + "/pause", { method: "POST" });
      update(row, await r.json());
    } catch {
      // The final PATCH may have finished just before Pause reached the server.
      try {
        update(row, await (await call(trusted(row.url))).json());
        if (row.status === "uploading") row.status = "paused";
      } catch (e) {
        row.message = String(e);
        if (row.offset === row.length) row.status = "received";
      }
    }
  }
  persist();
}
function choose(e: Event) {
  for (const file of (e.target as HTMLInputElement).files || []) {
    if (request.value && file.size > request.value.maxFileBytes) {
      error.value = file.name + " exceeds the per-file limit.";
      continue;
    }
    const name = file.webkitRelativePath || file.name;
    const existing = rows.value.find(
      (r) =>
        r.name === name &&
        r.length === file.size &&
        r.modified === file.lastModified &&
        canResume(r)
    );
    const row = existing || {
      id: operationID(),
      name,
      length: file.size,
      modified: file.lastModified,
      offset: 0,
      status: "queued",
    };
    if (active.value.has(row.id)) continue;
    row.file = file;
    row.status = "queued";
    if (!existing) rows.value.push(row);
    persist();
    void queue();
  }
  (e.target as HTMLInputElement).value = "";
}
async function queue() {
  for (const row of rows.value) {
    if (active.value.size >= 2) return;
    if (row.status === "queued" && row.file) void run(row);
  }
}
function reselect(row: Row, e: Event) {
  const file = (e.target as HTMLInputElement).files?.[0];
  if (!file) return;
  (e.target as HTMLInputElement).value = "";
  if (file.size !== row.length || file.lastModified !== row.modified) {
    error.value =
      "Reselect the same original file (size and modification date must match).";
    return;
  }
  row.file = file;
  row.status = "queued";
  void queue();
}
async function cancel(row: Row) {
  controls.get(row.id)?.abort();
  try {
    if (row.url) await call(trusted(row.url), { method: "DELETE" });
    row.status = "cancelled";
    row.file = undefined;
    persist();
    await refresh();
  } catch (e) {
    row.message = String(e);
    await refresh(true);
  }
}
async function retry(row: Row) {
  try {
    if (row.url) {
      const info = await (
        await call(trusted(row.url) + "/retry", { method: "POST" })
      ).json();
      update(row, info);
      persist();
    }
  } catch (e) {
    row.message = String(e);
  }
}
async function batchPause() {
  for (const row of rows.value)
    if (row.status === "queued") row.status = "paused";
  await Promise.all(
    rows.value.filter((row) => active.value.has(row.id)).map(pause)
  );
  persist();
}
async function retryFailed() {
  for (const row of rows.value)
    if (row.status === "failed") {
      if (row.canRetry) void retry(row);
      else if (row.file) {
        row.status = "queued";
      }
    }
  void queue();
}
function forget(row: Row) {
  rows.value = rows.value.filter((r) => r.id !== row.id);
  persist();
}
function leaving(e: BeforeUnloadEvent) {
  if (active.value.size) e.preventDefault();
}
onMounted(async () => {
  try {
    const stored = JSON.parse(localStorage.getItem(storageKey) || "[]");
    if (Array.isArray(stored))
      rows.value = stored
        .filter(
          (r) =>
            r &&
            typeof r.name === "string" &&
            typeof r.id === "string" &&
            Number.isSafeInteger(r.length) &&
            r.length >= 0
        )
        .slice(0, 1000)
        .map((r) => ({
          ...r,
          file: undefined,
          status: ["uploading", "verifying", "queued"].includes(r.status)
            ? "needs_file"
            : r.status,
        }));
  } catch {
    /* malformed local records do not grant access */
  }
  await refresh(true);
  timer = window.setInterval(() => {
    void refresh();
    void queue();
  }, 2500);
  window.addEventListener("beforeunload", leaving);
});
onBeforeUnmount(() => {
  closed = true;
  clearInterval(timer);
  for (const stop of controls.values()) stop.abort();
  window.removeEventListener("beforeunload", leaving);
  persist();
});
</script>
<style scoped>
.request-page {
  margin: 0 !important;
  width: 100% !important;
  padding: 2em 0;
}
.request-page > .workspace {
  max-width: 58rem;
}
.request-symbol {
  font-size: 2.5em;
  color: var(--blue);
}
</style>
