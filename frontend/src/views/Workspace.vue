<template>
  <HeaderBar showMenu showLogo />
  <section class="workspace workspace-shell">
    <div class="workspace-heading">
      <div>
        <h1>Workspace</h1>
        <p>Transfers, recovery and file activity</p>
      </div>
      <router-link class="button button--flat" to="/files/"
        >Back to files</router-link
      >
    </div>
    <nav class="workspace-tabs" aria-label="Workspace sections">
      <router-link
        v-for="item in tabs"
        :key="item.id"
        :to="'/workspace/' + item.id"
        :aria-current="tab === item.id ? 'page' : undefined"
        ><i class="material-icons" aria-hidden="true">{{ item.icon }}</i
        >{{ item.label }}</router-link
      >
    </nav>
    <Suspense
      ><component :is="view" :key="tab" /><template #fallback
        ><p role="status">Loading workspace…</p></template
      ></Suspense
    >
  </section>
</template>
<script setup lang="ts">
import { computed, defineAsyncComponent } from "vue";
import { useRoute } from "vue-router";
import { useAuthStore } from "@/stores/auth";
import HeaderBar from "@/components/header/HeaderBar.vue";
import "@/css/workspace.css";
const route = useRoute(),
  auth = useAuthStore();
const entries = [
  {
    id: "transfers",
    label: "Transfers",
    icon: "swap_vert",
    view: defineAsyncComponent(() => import("./workspace/Transfers.vue")),
  },
  {
    id: "activity",
    label: "Activity & jobs",
    icon: "history",
    view: defineAsyncComponent(() => import("./workspace/Activity.vue")),
  },
  {
    id: "storage",
    label: "Storage",
    icon: "storage",
    view: defineAsyncComponent(() => import("./workspace/Storage.vue")),
  },
  {
    id: "recycle",
    label: "Recycle bin",
    icon: "delete_outline",
    view: defineAsyncComponent(() => import("./workspace/Recycle.vue")),
  },
  {
    id: "security",
    label: "Security",
    icon: "verified_user",
    view: defineAsyncComponent(() => import("./workspace/Security.vue")),
  },
  {
    id: "search",
    label: "Find files",
    icon: "manage_search",
    view: defineAsyncComponent(() => import("./workspace/Discovery.vue")),
  },
  {
    id: "requests",
    label: "File requests",
    icon: "inbox",
    view: defineAsyncComponent(() => import("./workspace/Requests.vue")),
  },
  {
    id: "integrations",
    label: "Integrations",
    icon: "hub",
    view: defineAsyncComponent(() => import("./workspace/Integrations.vue")),
  },
  {
    id: "tokens",
    label: "API tokens",
    icon: "key",
    view: defineAsyncComponent(() => import("./workspace/Tokens.vue")),
  },
];
const tabs = computed(() =>
  entries.filter((i) => i.id !== "requests" || auth.user?.perm.share)
);
const tab = computed(() =>
  typeof route.params.tab === "string" ? route.params.tab : "transfers"
);
const view = computed(
  () => (tabs.value.find((i) => i.id === tab.value) || tabs.value[0]).view
);
</script>
