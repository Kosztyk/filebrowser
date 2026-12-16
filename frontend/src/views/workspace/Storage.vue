<template>
  <p class="error" role="alert" v-if="error">{{ error }}</p>
  <p class="notice" role="status" v-if="message">{{ message }}</p>
  <section class="panel">
    <div class="row-head">
      <h2>Storage & quotas</h2>
      <div class="toolbar">
        <label class="check" v-if="auth.user?.perm.admin"
          ><input type="checkbox" v-model="all" @change="load" />Show every
          user</label
        ><button @click="load">Refresh</button
        ><button :disabled="busy" @click="reconcile">Reconcile usage</button>
      </div>
    </div>
    <p>
      Quotas include recoverable contents and incomplete transfers. Purging
      retained files or removing prepared archives frees quota. Users with
      overlapping scopes share the same underlying files.
    </p>
    <article class="item" v-for="row in data?.items" :key="row.owner">
      <h3>{{ row.username }}</h3>
      <p v-if="row.error" class="error">{{ row.error }}</p>
      <template v-else
        ><div class="numbers">
          <div>
            <small>Used</small><strong>{{ filesize(row.usedBytes) }}</strong>
          </div>
          <div>
            <small>Reserved for uploads</small
            ><strong>{{ filesize(row.reservedBytes) }}</strong>
          </div>
          <div>
            <small>Quota</small
            ><strong>{{
              row.quotaBytes ? filesize(row.quotaBytes) : "Unlimited"
            }}</strong>
          </div>
          <div v-if="row.remainingBytes !== undefined">
            <small>Remaining quota</small
            ><strong>{{ filesize(row.remainingBytes) }}</strong>
          </div>
        </div>
        <meter
          v-if="row.quotaBytes"
          :value="Math.min(row.usedBytes + row.reservedBytes, row.quotaBytes)"
          :max="row.quotaBytes"
          :aria-label="row.username + ' storage quota'"
        />
        <div class="scroll">
          <table>
            <thead>
              <tr>
                <th>Category</th>
                <th>Usage</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="(value, key) in row.amounts" :key="key">
                <td>{{ categoryLabels[key] || key }}</td>
                <td>{{ filesize(Number(value)) }}</td>
              </tr>
            </tbody>
          </table>
        </div>
        <p v-if="row.volume">
          Volume free: {{ filesize(row.volume.free) }} of
          {{ filesize(row.volume.total) }} · Minimum reserve
          {{ filesize(row.volume.reserve) }}
        </p>
        <small
          >Last reconciled {{ localDate(row.updated) }} ·
          {{ row.entries.toLocaleString() }} entries</small
        ></template
      >
    </article>
    <p v-if="auth.user?.perm.admin">
      <router-link to="/settings/users">Manage per-user quotas</router-link>
    </p>
  </section>
  <section class="panel" v-if="data">
    <h2>
      {{
        auth.user?.perm.admin ? "Server working space" : "Your working space"
      }}
    </h2>
    <p>
      {{
        auth.user?.perm.admin
          ? "Prepared download archives"
          : "Your prepared downloads"
      }}: {{ filesize(data.preparedDownloadsBytes) }}
      <template v-if="data.serverMetadataBytes != null">
        · Durable journal and indexes:
        {{ filesize(data.serverMetadataBytes) }}</template
      >
    </p>
    <p>{{ data.metadataNote }}</p>
  </section>
  <ObjectStorage v-if="auth.user?.perm.admin" />
</template>
<script setup lang="ts">
import { ref, onMounted } from "vue";
import ObjectStorage from "./ObjectStorage.vue";
import { productGet, productSend, localDate } from "@/api/product";
import { useAuthStore } from "@/stores/auth";
import { filesize } from "@/utils";
import { waitForJob } from "@/api/jobs";
const auth = useAuthStore(),
  data = ref<any>(),
  error = ref(""),
  message = ref(""),
  all = ref(false),
  busy = ref(false);
const categoryLabels: Record<string, string> = {
  files: "Current files",
  history: "Previous versions",
  trash: "Recycle bin",
  quarantine: "Quarantine",
  staging: "Incomplete / temporary files",
  other: "Prepared archives and other retained space",
};
async function load() {
  try {
    data.value = await productGet("storage?all=" + all.value);
    error.value = "";
  } catch (e) {
    error.value = String(e);
  }
}
async function reconcile() {
  busy.value = true;
  message.value =
    "Reconciliation queued. Progress remains available in Activity & jobs.";
  try {
    const j = await productSend("storage", {});
    await waitForJob(j.id);
    await load();
    message.value = "Usage reconciled.";
  } catch (e) {
    error.value = String(e);
  } finally {
    busy.value = false;
  }
}
onMounted(load);
</script>
