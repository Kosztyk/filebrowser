<template>
  <details v-if="path" @toggle="load" class="version-history">
    <summary>Version history & recovery</summary>
    <p>
      Previous contents are retained according to the server policy and count
      toward your storage quota.
    </p>
    <p v-if="error" role="alert">{{ error }}</p>
    <p v-if="!versions.length">No previous version is available.</p>
    <article v-for="v in versions" :key="v.id">
      <p>{{ new Date(v.created).toLocaleString() }} · {{ filesize(v.size) }}</p>
      <div class="version-actions">
        <a class="button button--flat" :href="download(v.id)"
          >Download previous contents</a
        ><button
          class="button button--flat"
          v-if="auth.user?.perm.modify"
          @click="restore(v.id)"
        >
          Restore this version
        </button>
      </div>
    </article>
    <p v-if="path">
      <button class="button button--flat" @click="favorite">
        {{ isFavorite ? "Remove favorite" : "Add to favorites" }}</button
      ><router-link to="/workspace/recycle">Open recycle bin</router-link> ·
      <router-link to="/workspace/security">Security status</router-link>
    </p>
  </details>
</template>
<script setup lang="ts">
import { computed, ref, watch } from "vue";
import { useFileStore } from "@/stores/file";
import { useAuthStore } from "@/stores/auth";
import { fetchJSON, fetchURL } from "@/api/utils";
import {
  productGet,
  productSend,
  productURL,
  expectedHeader,
} from "@/api/product";
import { encodePath } from "@/utils/url";
import { filesize } from "@/utils";
const store = useFileStore(),
  auth = useAuthStore(),
  versions = ref<any[]>([]),
  error = ref(""),
  isFavorite = ref(false);
const path = computed(() => {
  const file = store.req?.isDir
    ? store.req.items[store.selected[0]]
    : store.req;
  return store.selected.length <= 1 && file && !file.isDir && !file.archive
    ? file.path
    : "";
});
const download = (id: string) => productURL("history" + path.value, { id });
async function load() {
  if (!path.value) return;
  try {
    versions.value = await fetchJSON("/api/history" + encodePath(path.value));
    const favorites = await productGet<any[]>("marks?kind=favorite");
    isFavorite.value = favorites.some((v) => v.path === path.value);
    error.value = "";
  } catch (e) {
    error.value = String(e);
  }
}
async function restore(id: string) {
  try {
    const context = await productGet("conflicts" + encodePath(path.value));
    if (
      !window.confirm(
        "Restore these previous contents? The current contents will be saved as a new previous version."
      )
    )
      return;
    await fetchURL("/api/history" + encodePath(path.value) + "?id=" + id, {
      method: "POST",
      headers: { "X-Expected-Version": expectedHeader(context.version) },
    });
    await load();
    store.reload = true;
  } catch (e) {
    error.value = String(e);
  }
}
async function favorite() {
  try {
    await productSend(
      "marks?kind=favorite",
      { path: path.value },
      isFavorite.value ? "DELETE" : "PUT"
    );
    isFavorite.value = !isFavorite.value;
  } catch (e) {
    error.value = String(e);
  }
}
watch(path, () => {
  versions.value = [];
  error.value = "";
});
</script>
<style scoped>
.version-history {
  margin: 1em 0;
}
.version-history article {
  padding: 0.5em 0;
  border-top: 1px solid var(--divider);
}
.version-actions {
  display: flex;
  flex-wrap: wrap;
  gap: 0.5em;
}
.version-history summary {
  cursor: pointer;
  font-weight: 500;
}
</style>
