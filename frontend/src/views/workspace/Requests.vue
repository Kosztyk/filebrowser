<template>
  <p class="error" role="alert" v-if="error">{{ error }}</p>
  <section class="panel" v-if="link">
    <h2>File Browser request link</h2>
    <p>
      This upload-only link is shown only when created or rotated. Keep it
      somewhere safe. It cannot be used to browse or download files.
    </p>
    <div class="toolbar">
      <input
        :value="link"
        readonly
        aria-label="Request link"
        @focus="($event.target as HTMLInputElement).select()"
      /><button @click="copy">Copy link</button
      ><button @click="link = ''">Hide</button>
    </div>
  </section>
  <section class="panel">
    <h2>Create a file request</h2>
    <p v-if="checking" role="status">Checking upload options…</p>
    <p v-if="configError" class="notice" role="status">
      Couldn’t check Erugo availability.
      <button type="button" @click="checkSharing">Try again</button>
    </p>
    <div
      v-if="erugo && auth.user?.perm.create"
      class="toolbar"
      role="radiogroup"
      aria-label="Where should uploads go?"
    >
      <label class="check">
        <input
          type="radio"
          name="request-provider"
          v-model="provider"
          value="erugo"
        />
        Erugo
      </label>
      <label class="check">
        <input
          type="radio"
          name="request-provider"
          v-model="provider"
          value="local"
        />
        File Browser folder
      </label>
    </div>
    <div v-if="erugo && provider === 'erugo'">
      <p>
        Email a reverse-share invitation. The recipient uploads files to Erugo,
        where you can manage the invitation.
      </p>
      <button
        class="primary"
        type="button"
        aria-haspopup="dialog"
        @click="layout.showHover('erugo-reverse-share')"
      >
        {{ $t("settings.erugoReverseShare") }}
      </button>
    </div>
    <form
      v-else-if="!checking && auth.user?.perm.create"
      @submit.prevent="create"
    >
      <p>
        Share an upload-only link to an existing File Browser folder. Set an
        expiry and upload limits, then track submissions below.
      </p>
      <div class="fields">
        <label
          >Title<input v-model="form.title" required maxlength="160" /></label
        ><label
          >Destination folder<input
            v-model="form.destination"
            required
            placeholder="/incoming" /></label
        ><label
          >Expires<input
            v-model="expiry"
            type="datetime-local"
            required /></label
        ><label
          >Total limit in bytes<input
            v-model.number="form.maxBytes"
            type="number"
            min="1"
            required /></label
        ><label
          >Per-file limit in bytes<input
            v-model.number="form.maxFileBytes"
            type="number"
            min="1"
            required /></label
        ><label
          >Maximum files<input
            v-model.number="form.maxFiles"
            type="number"
            min="1"
            max="100000"
            required /></label
        ><label
          >Allowed extensions (optional)<input
            v-model="extensions"
            placeholder=".pdf, .jpg"
        /></label>
      </div>
      <button class="primary" :disabled="busy">Create upload-only link</button>
    </form>
    <p v-else-if="!checking" class="notice">
      You need permission to create files to request uploads into a File Browser
      folder.
    </p>
  </section>
  <section
    class="panel"
    v-if="requests.length || (!checking && provider === 'local')"
  >
    <div class="row-head">
      <h2>Your File Browser links</h2>
      <button @click="load">Refresh</button>
    </div>
    <p class="empty" v-if="!requests.length">No request inboxes yet.</p>
    <article class="item" v-for="v in requests" :key="v.id">
      <div class="row-head">
        <h3>{{ v.title }}</h3>
        <span class="badge">{{
          v.revoked
            ? "Revoked"
            : new Date(v.expires).getTime() < Date.now()
              ? "Expired"
              : "Accepting uploads"
        }}</span>
      </div>
      <p>{{ v.destination }} · Expires {{ localDate(v.expires) }}</p>
      <p>
        {{ v.receivedFiles }} received / {{ v.maxFiles }} files ·
        {{ filesize(v.receivedBytes) }} received ·
        {{ filesize(v.reservedBytes) }} reserved /
        {{ filesize(v.maxBytes) }} total
      </p>
      <meter
        :value="v.receivedBytes + v.reservedBytes"
        :max="v.maxBytes"
        :aria-label="v.title + ' capacity'"
      />
      <div class="toolbar">
        <button @click="receipts(v)">View submissions</button
        ><button @click="rotate(v)" :disabled="busy">Rotate link</button
        ><button
          class="danger"
          v-if="!v.revoked"
          @click="revoke(v)"
          :disabled="busy"
        >
          Revoke
        </button>
      </div>
      <div class="scroll" v-if="selected === v.id">
        <table>
          <thead>
            <tr>
              <th>Submitted name</th>
              <th>Size</th>
              <th>Status</th>
              <th>Created</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="receipt in submissions" :key="receipt.id">
              <td>{{ receipt.name }}</td>
              <td>{{ filesize(receipt.length) }}</td>
              <td>{{ receipt.state }}</td>
              <td>{{ localDate(receipt.created) }}</td>
            </tr>
          </tbody>
        </table>
        <button v-if="receiptNext" @click="receipts(v, false)">
          More submissions
        </button>
      </div>
    </article>
  </section>
</template>
<script setup lang="ts">
import { ref, reactive, onMounted } from "vue";
import { productGet, productSend, localDate, localExpiry } from "@/api/product";
import { config as shareConfig } from "@/api/share";
import { useAuthStore } from "@/stores/auth";
import { useLayoutStore } from "@/stores/layout";
import { filesize } from "@/utils";
import { requestLink } from "@/utils/url";
import { baseURL } from "@/utils/constants";
const auth = useAuthStore();
const layout = useLayoutStore();
const checking = ref(true);
const configError = ref(false);
const erugo = ref(false);
const provider = ref<"erugo" | "local">("local");
async function checkSharing() {
  checking.value = true;
  configError.value = false;
  try {
    const config = await shareConfig();
    erugo.value =
      config.backend === "erugo" && config.enabled && config.reverseShare;
    provider.value = erugo.value ? "erugo" : "local";
  } catch {
    configError.value = true;
  } finally {
    checking.value = false;
  }
}
const form = reactive({
    title: "",
    destination: "/",
    maxBytes: 10737418240,
    maxFileBytes: 2147483648,
    maxFiles: 100,
  }),
  expiry = ref(localExpiry(7)),
  extensions = ref(""),
  requests = ref<any[]>([]),
  link = ref(""),
  error = ref(""),
  busy = ref(false),
  selected = ref(""),
  submissions = ref<any[]>([]),
  receiptNext = ref("");
function showLink(value: string) {
  link.value = requestLink(value, baseURL);
}
async function load() {
  try {
    requests.value = await productGet("requests");
    error.value = "";
  } catch (e) {
    error.value = String(e);
  }
}
async function create() {
  if (busy.value) return;
  busy.value = true;
  link.value = "";
  try {
    const r = await productSend("requests", {
      ...form,
      expires: new Date(expiry.value).toISOString(),
      allowedExtensions: extensions.value
        .split(",")
        .map((s) => s.trim())
        .filter(Boolean),
    });
    showLink(r.link);
    await load();
  } catch (e) {
    error.value = String(e);
  } finally {
    busy.value = false;
  }
}
async function rotate(v: any) {
  if (
    !window.confirm(
      "Rotate this request link? Previous links and their unfinished upload sessions will stop accepting data."
    )
  )
    return;
  if (busy.value) return;
  busy.value = true;
  link.value = "";
  try {
    const r = await productSend("requests/" + v.id, {});
    showLink(r.link);
    await load();
  } catch (e) {
    error.value = String(e);
  } finally {
    busy.value = false;
  }
}
async function revoke(v: any) {
  if (
    !window.confirm("Revoke this request link and stop unfinished submissions?")
  )
    return;
  if (busy.value) return;
  busy.value = true;
  try {
    await productSend("requests/" + v.id, undefined, "DELETE");
    if (link.value.includes("/request/" + v.id + ".")) link.value = "";
    await load();
  } catch (e) {
    error.value = String(e);
  } finally {
    busy.value = false;
  }
}
async function receipts(v: any, reset = true) {
  try {
    const r = await productGet(
      "requests/" +
        v.id +
        "?cursor=" +
        encodeURIComponent(reset ? "" : receiptNext.value)
    );
    selected.value = v.id;
    submissions.value = reset ? r.items : [...submissions.value, ...r.items];
    receiptNext.value = r.nextCursor;
  } catch (e) {
    error.value = String(e);
  }
}
async function copy() {
  try {
    await navigator.clipboard.writeText(link.value);
  } catch {
    error.value = "Select the link and copy it using your browser.";
  }
}
onMounted(load);
onMounted(() => {
  if (auth.user?.perm.download) void checkSharing();
  else checking.value = false;
});
</script>
