<template>
  <p class="error" v-if="error" role="alert">{{ error }}</p>
  <p class="notice" v-if="message" role="status">{{ message }}</p>
  <section class="panel">
    <div class="row-head">
      <h2>Security scan status</h2>
      <button @click="load">Refresh</button>
    </div>
    <p>
      Each result belongs to one file version. Files changed since the scan show
      as stale. Known infected versions are blocked from reading and sharing.
    </p>
    <form class="toolbar" @submit.prevent="scan(path)">
      <label
        >File or folder<input v-model="path" required placeholder="/" /></label
      ><button class="primary" :disabled="busy">Scan now</button>
    </form>
    <p v-if="data">
      Automatic scanning: {{ data.scannerEnabled ? "Enabled" : "Disabled" }} ·
      Automatic size limit {{ filesize(data.automaticMaxBytes || 20971520) }}
    </p>
    <p class="empty" v-if="!items.length">No scans recorded.</p>
    <article class="item" v-for="v in items" :key="v.path">
      <div class="row-head">
        <h3>{{ v.path }}</h3>
        <span
          class="badge"
          :class="{
            good: v.current && v.scan.status === 'clean',
            bad: v.scan.status === 'infected',
            warning: !v.current,
          }"
          >{{ v.current ? v.scan.status : "stale · " + v.scan.status }}</span
        >
      </div>
      <p>{{ v.scan.message }}</p>
      <small
        >{{ localDate(v.checked)
        }}{{ v.quarantineId ? " · moved to quarantine" : "" }}</small
      >
      <div class="toolbar">
        <button v-if="!v.quarantineId" @click="scan(v.path)" :disabled="busy">
          Rescan</button
        ><button
          v-if="
            v.current &&
            v.scan.status === 'infected' &&
            !v.quarantineId &&
            auth.user?.perm.delete
          "
          @click="quarantine(v)"
          :disabled="busy"
        >
          Quarantine this version
        </button>
      </div>
    </article>
    <div class="paging" v-if="data?.total > 50">
      <button
        :disabled="offset === 0"
        @click="
          offset -= 50;
          load();
        "
      >
        Previous</button
      ><span
        >{{ offset + 1 }}–{{ Math.min(offset + 50, data.total) }} of
        {{ data.total }}</span
      ><button
        :disabled="offset + 50 >= data.total"
        @click="
          offset += 50;
          load();
        "
      >
        Next
      </button>
    </div>
  </section>
  <RetainedList kind="quarantine" :key="generation" />
</template>
<script setup lang="ts">
import { ref, onMounted } from "vue";
import { productGet, productSend, localDate } from "@/api/product";
import { useAuthStore } from "@/stores/auth";
import { filesize } from "@/utils";
import { waitForJob } from "@/api/jobs";
import RetainedList from "./RetainedList.vue";
const auth = useAuthStore(),
  data = ref<any>(),
  items = ref<any[]>([]),
  error = ref(""),
  message = ref(""),
  path = ref("/"),
  busy = ref(false),
  offset = ref(0),
  generation = ref(0);
async function load() {
  try {
    data.value = await productGet(
      "security?offset=" + offset.value + "&limit=50"
    );
    items.value = data.value.items;
    error.value = "";
  } catch (e) {
    error.value = String(e);
  }
}
async function scan(value: string) {
  busy.value = true;
  try {
    const j = await productSend("security", { path: value });
    message.value =
      "Scan queued. You can navigate away; results remain in Activity & jobs.";
    await waitForJob(j.id);
    await load();
    generation.value++;
    message.value = "Scan completed.";
  } catch (e) {
    error.value = String(e);
  } finally {
    busy.value = false;
  }
}
async function quarantine(v: any) {
  busy.value = true;
  try {
    await productSend("security", {
      path: v.path,
      action: "quarantine",
      version: v.version,
    });
    await load();
    generation.value++;
  } catch (e) {
    error.value = String(e);
  } finally {
    busy.value = false;
  }
}
onMounted(load);
</script>
