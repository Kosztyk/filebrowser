<template>
  <p class="error" v-if="error" role="alert">{{ error }}</p>
  <section class="panel">
    <div class="row-head">
      <h2>Integration health & compatibility</h2>
      <button @click="load">Refresh</button>
    </div>
    <p>{{ data?.note }}</p>
    <p v-if="auth.user?.perm.admin">
      <router-link to="/settings/global">Configure integrations</router-link> ·
      <router-link to="/settings/system"
        >System settings, limits & sessions</router-link
      >
    </p>
    <article class="item" v-for="v in data?.items" :key="v.name">
      <div class="row-head">
        <h3>{{ serviceNames[v.name] || v.name }}</h3>
        <span
          class="badge"
          :class="{
            good: v.compatibility === 'verified_contract',
            bad: v.status === 'error',
          }"
          >{{ v.compatibility.replaceAll("_", " ") }}</span
        >
      </div>
      <p>{{ v.contract }}</p>
      <p>Operations: {{ v.operations.join(", ") }}</p>
      <p>
        Reported version: {{ v.version }} · Last checked
        {{ localDate(v.checked) }}
      </p>
      <p v-if="v.message">{{ v.message }}</p>
      <p class="notice" v-for="(reason, index) in v.blocked" :key="index">
        {{ reason }}
      </p>
      <details v-if="Object.keys(v.capabilities).length">
        <summary>Capabilities and limitations</summary>
        <dl>
          <template v-for="(value, key) in v.capabilities" :key="key"
            ><dt>{{ key }}</dt>
            <dd>
              {{ typeof value === "object" ? JSON.stringify(value) : value }}
            </dd></template
          >
        </dl>
      </details>
      <div class="toolbar">
        <button
          v-if="auth.user?.perm.admin"
          :disabled="Boolean(checking) || !v.configured"
          @click="probe(v.name)"
        >
          {{ checking === v.name ? "Testing…" : "Test saved connection & API" }}
        </button>
      </div>
    </article>
  </section>
  <section class="panel" v-if="system">
    <h2>Build information</h2>
    <p>
      File Browser {{ system.version }} · {{ system.os }} / {{ system.arch }}
    </p>
    <p>Build {{ system.build }}</p>
    <p class="path">
      Source checksum <code>{{ system.sourceChecksum }}</code>
    </p>
    <p>{{ system.features?.join(" · ") }}</p>
  </section>
</template>
<script setup lang="ts">
import { ref, onMounted } from "vue";
import { productGet, productSend, localDate } from "@/api/product";
import { useAuthStore } from "@/stores/auth";
const serviceNames: Record<string, string> = {
  convertx: "ConvertX",
  erugo: "Erugo",
  clamav: "ClamAV",
  collabora: "Collabora / WOPI",
};
const auth = useAuthStore(),
  data = ref<any>(),
  system = ref<any>(),
  checking = ref(""),
  error = ref("");
async function load() {
  try {
    data.value = await productGet("integrations");
    system.value = await productGet("system");
    error.value = "";
  } catch (e) {
    error.value = String(e);
  }
}
async function probe(name: string) {
  checking.value = name;
  try {
    await productSend("diagnostics/" + name, {});
    await load();
  } catch (e) {
    error.value = String(e);
  } finally {
    checking.value = "";
  }
}
onMounted(load);
</script>
