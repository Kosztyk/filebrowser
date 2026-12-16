<template>
  <p class="error" role="alert" v-if="error">{{ error }}</p>
  <p class="notice" role="status" v-if="message">{{ message }}</p>
  <section class="panel">
    <div class="row-head">
      <h2>{{ kind === "trash" ? "Recycle bin" : "Quarantined files" }}</h2>
      <button @click="load">Refresh</button>
    </div>
    <p>
      {{
        kind === "trash"
          ? "Deleted files and folders remain recoverable until their retention expires. Restoring a replacement keeps the displaced contents recoverable."
          : "Quarantined contents cannot be browsed or downloaded. Release requires a fresh clean scan under the current scanner policy."
      }}
    </p>
    <p class="empty" v-if="!items.length">
      {{
        kind === "trash"
          ? "The recycle bin is empty."
          : "No files are quarantined."
      }}
    </p>
    <article class="item" v-for="v in items" :key="v.id">
      <div class="row-head">
        <h3>{{ v.path }}</h3>
        <span
          class="badge"
          :class="{
            bad: v.scan?.status === 'infected',
            good: v.scan?.status === 'clean',
          }"
          >{{ kind === "quarantine" ? v.scan?.status : v.state }}</span
        >
      </div>
      <p>
        {{ v.isDir ? "Folder · " : "" }}{{ filesize(v.size) }} ·
        {{ v.files.toLocaleString() }} files · Removed
        {{ localDate(v.created) }} · Expires {{ localDate(v.expires) }}
      </p>
      <p v-if="v.message">{{ v.message }}</p>
      <p v-if="v.scan?.message">{{ v.scan.message }}</p>
      <div class="toolbar">
        <button
          v-if="kind === 'quarantine' && v.state === 'retained'"
          @click="rescan(v)"
          :disabled="busy"
        >
          Rescan</button
        ><button
          v-if="v.state === 'retained' && auth.user?.perm.create"
          @click="edit(v)"
          :disabled="
            busy || (kind === 'quarantine' && v.scan?.status !== 'clean')
          "
        >
          {{ kind === "trash" ? "Restore…" : "Release…" }}</button
        ><button
          class="danger"
          v-if="
            auth.user?.perm.delete && ['retained', 'failed'].includes(v.state)
          "
          @click="purge(v)"
          :disabled="busy"
        >
          Delete permanently
        </button>
      </div>
      <form v-if="selected?.id === v.id" @submit.prevent="restore(v)">
        <div class="fields">
          <label
            >Restore destination<input
              v-model="target"
              :disabled="Boolean(v.uploadId)"
              required /></label
          ><label
            >If the destination exists<select
              v-model="conflict"
              aria-label="If the destination exists"
            >
              <option value="">Stop and show conflict</option>
              <option value="keep-both">Keep both with a new name</option>
              <option
                v-if="auth.user?.perm.modify && auth.user?.perm.delete"
                value="replace"
              >
                {{
                  v.uploadId
                    ? "Replace and save the prior version"
                    : "Replace and recycle existing contents"
                }}
              </option>
            </select></label
          >
        </div>
        <div class="toolbar">
          <button class="primary" :disabled="busy">
            {{
              kind === "trash"
                ? "Restore now"
                : v.uploadId
                  ? "Queue release"
                  : "Release now"
            }}</button
          ><button type="button" @click="selected = undefined">Cancel</button>
        </div>
      </form>
    </article>
    <div class="paging" v-if="total > 50">
      <button
        :disabled="offset === 0"
        @click="
          offset -= 50;
          load();
        "
      >
        Previous</button
      ><span
        >{{ offset + 1 }}–{{ Math.min(offset + 50, total) }} of
        {{ total }}</span
      ><button
        :disabled="offset + 50 >= total"
        @click="
          offset += 50;
          load();
        "
      >
        Next
      </button>
    </div>
  </section>
</template>
<script setup lang="ts">
import { ref, onMounted } from "vue";
import { useAuthStore } from "@/stores/auth";
import { productGet, productSend, localDate } from "@/api/product";
import { filesize } from "@/utils";
import { waitForJob } from "@/api/jobs";
const props = defineProps<{ kind: "trash" | "quarantine" }>(),
  auth = useAuthStore(),
  items = ref<any[]>([]),
  total = ref(0),
  offset = ref(0),
  busy = ref(false),
  error = ref(""),
  message = ref(""),
  selected = ref<any>(),
  target = ref(""),
  conflict = ref("");
async function load() {
  try {
    const result = await productGet(
      `${props.kind}?offset=${offset.value}&limit=50`
    );
    items.value = result.items;
    total.value = result.total;
    error.value = "";
  } catch (e) {
    error.value = String(e);
  }
}
function edit(v: any) {
  selected.value = v;
  target.value = v.path;
  conflict.value = "";
}
async function restore(v: any) {
  busy.value = true;
  try {
    await productSend(`${props.kind}/${v.id}`, {
      destination: target.value,
      conflict: conflict.value,
    });
    selected.value = undefined;
    await load();
    message.value =
      props.kind === "trash"
        ? "Contents restored."
        : v.uploadId
          ? "Release queued. The upload will be scanned again before publication."
          : "File released.";
  } catch (e) {
    error.value = String(e);
  } finally {
    busy.value = false;
  }
}
async function purge(v: any) {
  if (!window.confirm(`Permanently delete ${v.path}? This cannot be undone.`))
    return;
  busy.value = true;
  try {
    await productSend(`${props.kind}/${v.id}`, undefined, "DELETE");
    await load();
  } catch (e) {
    error.value = String(e);
  } finally {
    busy.value = false;
  }
}
async function rescan(v: any) {
  busy.value = true;
  try {
    const j = await productSend(`quarantine/${v.id}/rescan`, {});
    message.value = "Scan queued. Its progress remains in Activity & jobs.";
    await waitForJob(j.id);
    await load();
  } catch (e) {
    error.value = String(e);
  } finally {
    busy.value = false;
  }
}
onMounted(load);
</script>
