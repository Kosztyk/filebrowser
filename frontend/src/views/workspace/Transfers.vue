<template>
  <p v-if="error" role="alert" class="error">{{ error }}</p>
  <section class="panel">
    <div class="row-head">
      <h2>Uploads</h2>
      <span class="badge">{{ store.pendingUploadCount }} active</span>
    </div>
    <p>
      Sessions survive navigation and restart. After reopening your browser,
      reselect the original file to continue. Its uploaded contents are verified
      before resuming.
    </p>
    <div class="toolbar">
      <button @click="batch('pause')" :disabled="busy">Pause active</button
      ><button @click="batch('resume')" :disabled="busy">
        Resume available</button
      ><button @click="batch('retry')" :disabled="busy">
        Retry failed only</button
      ><button @click="store.clearCompleted()">Clear completed</button>
    </div>
    <form v-if="auth.user?.perm.create" class="fields" @submit.prevent>
      <label
        >Upload destination<input
          v-model="destination"
          placeholder="/" /></label
      ><label class="file-choice"
        >Choose files<input
          type="file"
          multiple
          @change="choose"
          aria-label="Choose files"
      /></label>
    </form>
    <p v-if="!store.allUploads.length" class="empty">No uploads yet.</p>
    <article
      class="item"
      v-for="item in store.allUploads"
      :key="item.id"
      :data-status="item.status"
    >
      <div class="row-head">
        <h3>{{ item.name }}</h3>
        <span
          class="badge"
          :class="{
            good: item.status === 'ready',
            bad: ['failed', 'infected', 'rejected'].includes(item.status),
          }"
          >{{ item.status.replaceAll("_", " ") }}</span
        >
      </div>
      <p class="path muted">{{ item.path }}</p>
      <progress
        :value="item.sentBytes"
        :max="item.totalBytes || 1"
        :aria-label="item.name"
      />
      <div class="row-head">
        <small
          >{{ filesize(item.sentBytes) }} /
          {{ filesize(item.totalBytes) }}</small
        ><small v-if="rates[item.id] > 0"
          >{{ filesize(rates[item.id]) }}/s · {{ eta(item) }}</small
        ><small v-if="item.scan">Scan: {{ item.scan.status }}</small>
        <small
          v-if="
            item.expiresAt &&
            !['ready', 'cancelled', 'expired', 'rejected'].includes(item.status)
          "
          >Resume before {{ localDate(item.expiresAt) }}</small
        >
      </div>
      <p v-if="item.message">{{ item.message }}</p>
      <div class="toolbar">
        <button
          v-if="['uploading', 'verifying'].includes(item.status)"
          @click="act(() => store.pause(item))"
        >
          Pause</button
        ><button
          v-if="resumable(item) && item.file"
          @click="store.resume(item)"
        >
          Resume</button
        ><label class="file-choice" v-if="resumable(item) && !item.file"
          >Reselect original file<input
            type="file"
            @change="reselect(item, $event)"
            :aria-label="'Reselect ' + item.name" /></label
        ><button
          v-if="item.status === 'failed' && item.canRetry"
          @click="act(() => store.retry(item))"
        >
          Retry processing</button
        ><button
          v-if="
            !['ready', 'expired', 'cancelled', 'rejected'].includes(item.status)
          "
          class="danger"
          @click="act(() => store.cancel(item))"
        >
          Cancel
        </button>
      </div>
    </article>
  </section>
  <section class="panel">
    <div class="row-head">
      <h2>Prepared downloads</h2>
      <button @click="load">Refresh</button>
    </div>
    <p>
      Prepare folders once, then download or resume them while the archive
      remains available. The CLI can resume an interrupted download
      automatically.
    </p>
    <form v-if="auth.user?.perm.download" @submit.prevent="prepare">
      <div class="fields">
        <label class="wide"
          >Files or folders (one full path per line)<textarea
            v-model="paths"
            placeholder="/photos"
            required
          /></label
        ><label>Archive name<input v-model="archiveName" required /></label>
      </div>
      <button class="primary" :disabled="busy">Prepare download</button>
    </form>
    <p v-if="!downloads.length" class="empty">No prepared downloads.</p>
    <article class="item" v-for="entry in downloads" :key="entry.job.id">
      <div class="row-head">
        <h3>{{ entry.artifact.name || "Folder archive" }}</h3>
        <span class="badge">{{
          entry.available
            ? "Ready"
            : entry.job.state === "succeeded"
              ? "Expired or removed"
              : entry.job.state
        }}</span>
      </div>
      <p>
        {{ entry.job.phase }} · {{ entry.job.completed.toLocaleString() }} bytes
        prepared
      </p>
      <progress
        v-if="['queued', 'running'].includes(entry.job.state)"
        :value="entry.job.total ? entry.job.completed : undefined"
        :max="entry.job.total || undefined"
      />
      <p v-if="entry.job.message">{{ entry.job.message }}</p>
      <p v-if="entry.artifact.expires">
        Expires {{ localDate(entry.artifact.expires) }} ·
        {{ filesize(entry.artifact.size || 0) }}
      </p>
      <div class="toolbar">
        <a
          class="button button--flat"
          v-if="entry.available"
          :href="artifactURL(entry.job.id)"
          >Download archive</a
        ><button
          v-if="['queued', 'running'].includes(entry.job.state)"
          @click="downloadAction(entry, 'cancel')"
        >
          Cancel preparation</button
        ><button
          v-if="entry.job.retryable"
          @click="downloadAction(entry, 'retry')"
        >
          Retry preparation</button
        ><button
          v-if="!['queued', 'running'].includes(entry.job.state)"
          @click="remove(entry)"
        >
          Remove prepared archive
        </button>
      </div>
    </article>
  </section>
</template>
<script setup lang="ts">
import { ref, onMounted, onBeforeUnmount } from "vue";
import { useUploadStore } from "@/stores/upload";
import { useAuthStore } from "@/stores/auth";
import { filesize } from "@/utils";
import { encodePath } from "@/utils/url";
import { uploadSelection } from "@/utils/fileActions";
import { useLayoutStore } from "@/stores/layout";
import { productGet, productSend, localDate } from "@/api/product";
import { artifactURL, controlJob } from "@/api/jobs";
const store = useUploadStore(),
  auth = useAuthStore(),
  error = ref(""),
  busy = ref(false),
  downloads = ref<any[]>([]),
  destination = ref("/"),
  paths = ref(""),
  archiveName = ref("download.zip"),
  rates = ref<Record<string, number>>({});
let timer: number;
const samples = new Map<string, { time: number; bytes: number }>();
const resumable = (i: Upload) =>
  ["paused", "needs_file", "failed"].includes(i.status) &&
  !i.canRetry &&
  i.sentBytes < i.totalBytes;
const eta = (i: Upload) => {
  const seconds = Math.ceil((i.totalBytes - i.sentBytes) / rates.value[i.id]);
  if (seconds < 60) return seconds + " s remaining";
  return seconds > 3600
    ? `${Math.ceil(seconds / 3600)} h remaining`
    : `${Math.ceil(seconds / 60)} min remaining`;
};
async function act(fn: () => unknown) {
  try {
    error.value = "";
    await fn();
  } catch (e) {
    error.value = String(e);
  }
}
async function load() {
  await act(async () => {
    downloads.value = await productGet("downloads");
  });
}
async function batch(action: string) {
  busy.value = true;
  try {
    if (action === "pause") {
      // Hold the queue before any running transfer frees a slot.
      for (const item of store.allUploads)
        if (item.file && item.status === "queued") item.status = "paused";
      await Promise.all(
        store.allUploads
          .filter(
            (item) =>
              item.file && ["uploading", "verifying"].includes(item.status)
          )
          .map((item) => act(() => store.pause(item)))
      );
      return;
    }
    for (const i of store.allUploads) {
      if (action === "resume" && resumable(i) && i.file) store.resume(i);
      if (action === "retry" && i.status === "failed") {
        if (i.canRetry) void act(() => store.retry(i));
        else if (i.file) store.resume(i);
      }
    }
  } finally {
    busy.value = false;
  }
}
async function choose(e: Event) {
  const base =
    "/files" + encodePath(destination.value.replace(/\/$/, "") + "/");
  await act(() =>
    uploadSelection(e, base, useLayoutStore(), (e) => {
      error.value = String(e);
    })
  );
}
function reselect(i: Upload, e: Event) {
  const f = (e.target as HTMLInputElement).files?.[0];
  if (f) void act(() => store.selectFile(i, f));
  (e.target as HTMLInputElement).value = "";
}
async function prepare() {
  busy.value = true;
  await act(async () => {
    await productSend("downloads", {
      items: paths.value
        .split("\n")
        .map((p) => p.trim())
        .filter(Boolean),
      name: archiveName.value,
    });
    await load();
  });
  busy.value = false;
}
async function downloadAction(entry: any, action: string) {
  await act(async () => {
    await controlJob(entry.job.id, action);
    await load();
  });
}
async function remove(entry: any) {
  await act(async () => {
    await productSend("downloads/" + entry.job.id, undefined, "DELETE");
    await load();
  });
}
onMounted(() => {
  store.start();
  void load();
  timer = window.setInterval(() => {
    const now = performance.now();
    for (const i of store.allUploads) {
      const old = samples.get(i.id);
      rates.value[i.id] =
        old && i.status === "uploading"
          ? Math.max(0, ((i.sentBytes - old.bytes) * 1000) / (now - old.time))
          : 0;
      samples.set(i.id, { time: now, bytes: i.sentBytes });
    }
    void load();
  }, 3000);
});
onBeforeUnmount(() => clearInterval(timer));
</script>
