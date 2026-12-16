<template>
  <p class="error" v-if="error" role="alert">{{ error }}</p>
  <section class="panel" v-if="secret">
    <h2>Save your API token</h2>
    <p>
      The full token is shown once. It can access only the selected folder and
      operations. Use it through FB_API_TOKEN or a private token file in the
      CLI.
    </p>
    <input
      :value="secret"
      type="text"
      readonly
      aria-label="New API token"
      @focus="($event.target as HTMLInputElement).select()"
    />
    <div class="toolbar">
      <button @click="copy">Copy token</button
      ><button @click="secret = ''">Hide token</button>
    </div>
  </section>
  <section class="panel">
    <h2>Create an API token</h2>
    <form @submit.prevent="create">
      <div class="fields">
        <label>Name<input v-model="form.name" required maxlength="100" /></label
        ><label
          >Folder scope<input
            v-model="form.path"
            required
            placeholder="/" /></label
        ><label
          >Expires<input
            v-model="expiry"
            type="datetime-local"
            required /></label
        ><label
          >Requests per minute<input
            v-model.number="form.requestsMinute"
            type="number"
            min="1"
            required /></label
        ><label
          >Maximum upload bytes (0 = owner limit)<input
            v-model.number="form.maxUploadBytes"
            type="number"
            min="0"
        /></label>
      </div>
      <div class="toolbar">
        <label class="check" v-for="scope in availableScopes" :key="scope"
          ><input type="checkbox" v-model="form.scopes" :value="scope" />{{
            scope
          }}</label
        >
      </div>
      <button class="primary" :disabled="busy || !form.scopes.length">
        Create token
      </button>
    </form>
    <p>
      Tokens inherit current user permissions and folder rules. Password
      changes, revocation, expiry or replacing the scoped directory invalidates
      them. They cannot manage users, settings or other tokens.
    </p>
  </section>
  <section class="panel">
    <div class="row-head">
      <h2>Your API tokens</h2>
      <button @click="load">Refresh</button>
    </div>
    <p class="empty" v-if="!tokens.length">No tokens created.</p>
    <article class="item" v-for="v in tokens" :key="v.id">
      <div class="row-head">
        <h3>{{ v.name }}</h3>
        <span class="badge">{{
          v.revoked
            ? "Revoked"
            : new Date(v.expires).getTime() < Date.now()
              ? "Expired"
              : "Active"
        }}</span>
      </div>
      <p>
        {{ v.path }} · {{ v.scopes.join(", ") }} ·
        {{ v.requestsMinute }} requests/minute
      </p>
      <p>
        Expires {{ localDate(v.expires) }} · Last used
        {{ localDate(v.lastUsed) }}
      </p>
      <button
        v-if="!v.revoked"
        class="danger"
        :disabled="busy"
        @click="revoke(v)"
      >
        Revoke token
      </button>
    </article>
  </section>
  <section class="panel">
    <h2>CLI transfer helper</h2>
    <p>
      The release includes <code>filebrowser-transfer.py</code>. It supports
      resumable uploads, ranged downloads, prepared folders and batch retry. See
      <code>CLI_TRANSFER_GUIDE.md</code> for installation and examples.
    </p>
    <pre>
export FB_API_TOKEN='your token'
python3 tools/filebrowser-transfer.py --server https://files.example.com upload ./large.iso /incoming/large.iso
python3 tools/filebrowser-transfer.py --server https://files.example.com download /incoming/large.iso ./large.iso
python3 tools/filebrowser-transfer.py --server https://files.example.com folder /photos ./photos.zip</pre>
  </section>
</template>
<script setup lang="ts">
import { computed, reactive, ref, onMounted } from "vue";
import { useAuthStore } from "@/stores/auth";
import { productGet, productSend, localDate, localExpiry } from "@/api/product";
const auth = useAuthStore(),
  form = reactive({
    name: "",
    path: "/",
    scopes: ["read", "upload", "jobs"],
    requestsMinute: 240,
    maxUploadBytes: 0,
  }),
  expiry = ref(localExpiry(30)),
  secret = ref(""),
  tokens = ref<any[]>([]),
  busy = ref(false),
  error = ref("");
const availableScopes = computed(() =>
  ["read", "upload", "write", "delete", "share", "jobs", "scan"].filter((s) =>
    s === "jobs" || s === "read" || s === "scan"
      ? s === "jobs" || auth.user?.perm.download
      : s === "upload"
        ? auth.user?.perm.create
        : s === "write"
          ? auth.user?.perm.create || auth.user?.perm.modify
          : s === "delete"
            ? auth.user?.perm.delete
            : auth.user?.perm.share
  )
);
form.scopes = form.scopes.filter((scope) =>
  availableScopes.value.includes(scope)
);
async function load() {
  try {
    const r = await productGet("tokens");
    tokens.value = r.items;
    form.requestsMinute = Math.min(form.requestsMinute, r.maxRequestsMinute);
    error.value = "";
  } catch (e) {
    error.value = String(e);
  }
}
async function create() {
  if (busy.value) return;
  busy.value = true;
  secret.value = "";
  try {
    const r = await productSend("tokens", {
      ...form,
      expires: new Date(expiry.value).toISOString(),
    });
    secret.value = r.token;
    await load();
  } catch (e) {
    error.value = String(e);
  } finally {
    busy.value = false;
  }
}
async function revoke(v: any) {
  if (
    !window.confirm("Revoke " + v.name + "? Active clients will stop working.")
  )
    return;
  if (busy.value) return;
  busy.value = true;
  try {
    await productSend("tokens/" + v.id, undefined, "DELETE");
    if (secret.value.startsWith("fbk_" + v.id + ".")) secret.value = "";
    await load();
  } catch (e) {
    error.value = String(e);
  } finally {
    busy.value = false;
  }
}
async function copy() {
  try {
    await navigator.clipboard.writeText(secret.value);
  } catch {
    error.value = "Select and copy the token using your browser.";
  }
}
onMounted(load);
</script>
