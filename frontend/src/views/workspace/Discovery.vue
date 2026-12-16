<template>
  <p class="error" role="alert" v-if="error">{{ error }}</p>
  <section class="panel">
    <div class="row-head">
      <h2>Find files</h2>
      <div class="toolbar">
        <span class="badge">Index {{ status?.state || "checking" }}</span
        ><button @click="build" :disabled="busy">
          {{ status?.state === "missing" ? "Build index" : "Rebuild index" }}
        </button>
      </div>
    </div>
    <p>
      Recursive search uses a persistent metadata catalog. Application changes
      are replayed automatically; external filesystem changes appear after
      reconciliation or a rebuild.
    </p>
    <small v-if="status?.catalog"
      >{{ status.catalog.count.toLocaleString() }} indexed entries · Built
      {{ localDate(status.catalog.indexed) }}</small
    >
    <div class="fields">
      <label
        >Name contains<input
          v-model="query.name"
          type="search"
          placeholder="Find a file or folder…" /></label
      ><label>Within folder<input v-model="query.path" placeholder="/" /></label
      ><label
        >Type<select v-model="query.type" aria-label="Type">
          <option value="">Any type</option>
          <option
            v-for="type in [
              'folder',
              'image',
              'video',
              'audio',
              'text',
              'pdf',
              'archive',
              'blob',
            ]"
            :key="type"
          >
            {{ type }}
          </option>
        </select></label
      ><label
        >Minimum bytes<input
          v-model="query.minSize"
          type="number"
          min="0" /></label
      ><label
        >Maximum bytes<input
          v-model="query.maxSize"
          type="number"
          min="0" /></label
      ><label>Modified after<input v-model="after" type="date" /></label
      ><label>Modified before<input v-model="before" type="date" /></label>
    </div>
    <p v-if="busy" role="status">Updating index…</p>
    <p v-else-if="!results.length" class="empty">
      {{
        status?.state === "missing"
          ? "Build your index to search this tree."
          : "No matching files."
      }}
    </p>
    <article class="item" v-for="v in results" :key="v.path">
      <div class="row-head">
        <router-link :to="fileLink(v.path)"
          ><i class="material-icons" aria-hidden="true">{{
            v.isDir ? "folder" : "insert_drive_file"
          }}</i>
          {{ v.path }}</router-link
        ><button
          @click="favorite(v.path)"
          :aria-label="
            favorites.has(v.path) ? 'Remove favorite' : 'Add favorite'
          "
        >
          {{ favorites.has(v.path) ? "★ Favorited" : "☆ Favorite" }}
        </button>
      </div>
      <small
        >{{ v.type }} · {{ v.isDir ? "Folder" : filesize(v.size) }} ·
        {{ localDate(v.modified) }}</small
      >
    </article>
    <div class="paging" v-if="cursor || cursors.length">
      <button :disabled="!cursors.length" @click="previous">Previous</button
      ><span>{{ results.length }} results on this page</span
      ><button :disabled="!cursor" @click="next">Next</button>
    </div>
  </section>
  <section class="panel">
    <div class="row-head">
      <h2>Favorites & recents</h2>
      <label
        >Show<select aria-label="Show" v-model="markKind" @change="loadMarks">
          <option value="favorite">Favorites</option>
          <option value="recent">Recently opened</option>
        </select></label
      >
    </div>
    <form
      class="toolbar"
      @submit.prevent="
        favorite(newFavorite);
        newFavorite = '';
      "
    >
      <label
        >Favorite a path<input
          v-model="newFavorite"
          placeholder="/projects"
          required /></label
      ><button>Add favorite</button>
    </form>
    <p class="empty" v-if="!marks.length">
      {{
        markKind === "favorite"
          ? "No favorites yet."
          : "Open a file to see it here."
      }}
    </p>
    <article class="item row-head" v-for="v in marks" :key="v.path">
      <div>
        <router-link v-if="v.exists" :to="fileLink(v.path)">{{
          v.path
        }}</router-link
        ><span v-else>{{ v.path }} · unavailable</span
        ><small> · {{ localDate(v.at) }}</small>
      </div>
      <button @click="removeMark(v)">Remove</button>
    </article>
  </section>
</template>
<script setup lang="ts">
import {
  ref,
  reactive,
  computed,
  onMounted,
  onBeforeUnmount,
  watch,
} from "vue";
import { productGet, productSend, localDate } from "@/api/product";
import { waitForJob } from "@/api/jobs";
import { encodePath } from "@/utils/url";
import { filesize } from "@/utils";
const query = reactive({
    name: "",
    path: "/",
    type: "",
    minSize: "",
    maxSize: "",
  }),
  after = ref(""),
  before = ref(""),
  status = ref<any>(),
  results = ref<any[]>([]),
  error = ref(""),
  busy = ref(false),
  cursor = ref(""),
  current = ref(""),
  generation = ref(""),
  cursors = ref<string[]>([]),
  marks = ref<any[]>([]),
  favoriteRows = ref<any[]>([]),
  markKind = ref("favorite"),
  newFavorite = ref("");
const favorites = computed(
  () => new Set(favoriteRows.value.map((v) => v.path))
);
let debounce: number,
  request = 0;
const fileLink = (p: string) => "/files" + encodePath(p);
async function loadMarks() {
  try {
    marks.value = await productGet("marks?kind=" + markKind.value);
    favoriteRows.value =
      markKind.value === "favorite"
        ? marks.value
        : await productGet("marks?kind=favorite");
  } catch (e) {
    error.value = String(e);
  }
}
async function search(reset = true) {
  const id = ++request;
  if (reset) {
    current.value = "";
    cursors.value = [];
    generation.value = "";
  }
  if (status.value?.state === "missing") return;
  const q = new URLSearchParams({
    ...query,
    cursor: current.value,
    generation: generation.value,
  });
  if (after.value)
    q.set("after", new Date(after.value + "T00:00:00").toISOString());
  if (before.value)
    q.set("before", new Date(before.value + "T23:59:59.999").toISOString());
  try {
    const r = await productGet("catalog/search?" + q);
    if (id !== request) return;
    results.value = r.items;
    cursor.value = r.nextCursor;
    generation.value = r.generation;
    error.value = "";
  } catch (e) {
    if (id === request) error.value = String(e);
  }
}
async function build() {
  busy.value = true;
  try {
    const j = await productSend("catalog", {});
    await waitForJob(j.id);
    status.value = await productGet("catalog");
    await search();
  } catch (e) {
    error.value = String(e);
  } finally {
    busy.value = false;
  }
}
async function favorite(path: string) {
  try {
    await productSend(
      "marks?kind=favorite",
      { path },
      favorites.value.has(path) ? "DELETE" : "PUT"
    );
    await loadMarks();
  } catch (e) {
    error.value = String(e);
  }
}
async function removeMark(v: any) {
  try {
    await productSend(
      "marks?kind=" + markKind.value,
      { path: v.path },
      "DELETE"
    );
    await loadMarks();
  } catch (e) {
    error.value = String(e);
  }
}
function next() {
  cursors.value.push(current.value);
  current.value = cursor.value;
  void search(false);
}
function previous() {
  current.value = cursors.value.pop() || "";
  void search(false);
}
watch(
  [query, after, before],
  () => {
    clearTimeout(debounce);
    debounce = window.setTimeout(() => void search(), 300);
  },
  { deep: true }
);
onMounted(async () => {
  try {
    status.value = await productGet("catalog");
    await search();
    await loadMarks();
  } catch (e) {
    error.value = String(e);
  }
});
onBeforeUnmount(() => {
  request++;
  clearTimeout(debounce);
});
</script>
