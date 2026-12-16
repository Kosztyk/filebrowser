<template>
  <section class="panel" v-if="settings && status">
    <div class="row-head">
      <h2>Optional object storage</h2>
      <span class="badge">{{
        status.enabled ? "S3 backend active" : "Local filesystem active"
      }}</span>
    </div>
    <p>{{ status.note }}</p>
    <p v-if="status.restartRequired" class="notice" role="status">
      Saved backend settings differ from the running service. Restart File
      Browser after preparing the empty root and credential environment.
    </p>
    <p>
      Service root: <code>{{ status.root }}</code
      >. Change it in the native service configuration to a separate empty
      directory before enabling S3. Your current files and mounted folders are
      preserved.
    </p>
    <p class="error" v-if="error" role="alert">{{ error }}</p>
    <p class="notice" v-if="message" role="status">{{ message }}</p>
    <form @submit.prevent="save">
      <label class="check"
        ><input type="checkbox" v-model="settings.objectStorage.enabled" />Use
        an S3-compatible object backend after restart</label
      >
      <div class="fields">
        <label
          >Endpoint URL<input
            v-model="settings.objectStorage.endpoint"
            placeholder="https://s3.example.com" /></label
        ><label
          >Existing private bucket<input
            v-model="settings.objectStorage.bucket"
            placeholder="filebrowser" /></label
        ><label
          >Dedicated prefix<input
            v-model="settings.objectStorage.prefix" /></label
        ><label>Region<input v-model="settings.objectStorage.region" /></label>
        <label
          >Access-key environment variable<input
            v-model="settings.objectStorage.accessKeyEnv"
            placeholder="FILEBROWSER_S3_ACCESS_KEY_ID" /></label
        ><label
          >Secret-key environment variable<input
            v-model="settings.objectStorage.secretKeyEnv"
            placeholder="FILEBROWSER_S3_SECRET_ACCESS_KEY" /></label
        ><label
          >Session-token environment variable (optional)<input
            v-model="settings.objectStorage.sessionTokenEnv"
            placeholder="FILEBROWSER_S3_SESSION_TOKEN" /></label
        ><label
          >Custom CA certificate file (optional)<input
            v-model="settings.objectStorage.caFile"
            placeholder="/etc/filebrowser-s3-ca.pem"
        /></label>
        <label
          >Multipart part size (MiB)<input
            type="number"
            min="8"
            max="512"
            v-model.number="settings.objectStorage.partMiB" /></label
        ><label
          >Local multipart cache limit (bytes)<input
            type="number"
            min="67108864"
            v-model.number="settings.objectStorage.cacheBytes" /></label
        ><label
          >Retired immutable payload retention (days)<input
            type="number"
            min="7"
            max="3650"
            v-model.number="settings.objectStorage.retiredDays" /></label
        ><label
          >Namespace lease (seconds)<input
            type="number"
            min="60"
            max="3600"
            v-model.number="settings.objectStorage.leaseSeconds" /></label
        ><label
          >Request timeout<input
            v-model="settings.objectStorage.requestTimeout"
            placeholder="30m"
        /></label>
      </div>
      <label class="check"
        ><input
          type="checkbox"
          v-model="settings.objectStorage.allowHTTP"
        />Allow an HTTP endpoint on a trusted network</label
      >
      <p>
        Set credential values in the service environment file. Enter only the
        matching variable names here. Use
        <code>FILEBROWSER_S3_ACCESS_KEY_ID</code>,
        <code>FILEBROWSER_S3_SECRET_ACCESS_KEY</code> and, if needed,
        <code>FILEBROWSER_S3_SESSION_TOKEN</code>. To select a profile, insert
        its name after <code>FILEBROWSER_S3_</code>, as in
        <code>FILEBROWSER_S3_BACKUP_ACCESS_KEY_ID</code>. HTTPS always verifies
        the server certificate.
      </p>
      <div class="toolbar">
        <button type="submit" class="primary" :disabled="busy">
          Save backend settings</button
        ><button type="button" @click="probe" :disabled="busy">
          Test API & multipart support
        </button>
      </div>
    </form>
    <p
      v-if="probeResult"
      :class="probeResult.status === 'ok' ? 'notice' : 'error'"
      role="status"
    >
      {{ probeResult.status }} · {{ probeResult.message }}
    </p>
    <details v-if="probeResult?.capabilities">
      <summary>Verified capabilities</summary>
      <pre>{{ JSON.stringify(probeResult.capabilities, null, 2) }}</pre>
    </details>
    <p class="muted">
      The capability test writes and removes a tiny isolated object and aborts
      its test multipart upload. It does not change the active file namespace.
    </p>
    <div class="numbers" v-if="status.metrics">
      <div>
        <small>Live payloads</small
        ><strong>{{ filesize(status.metrics.payloadBytes) }}</strong>
      </div>
      <div>
        <small>Retired payloads awaiting cleanup</small
        ><strong>{{ filesize(status.metrics.retiredPayloadBytes) }}</strong>
      </div>
      <div>
        <small>Local multipart tails</small
        ><strong>{{ filesize(status.metrics.tailBytes) }}</strong>
      </div>
      <div>
        <small>Incomplete multipart sessions</small
        ><strong>{{ status.metrics.multipartSessions }}</strong>
      </div>
    </div>
    <p>
      Object capacity is controlled by your provider and per-user quotas. Native
      backups must include the namespace database and multipart tails; use
      object export for a provider-independent backup. See
      <code>OBJECT_STORAGE_GUIDE.md</code>.
    </p>
  </section>
</template>
<script setup lang="ts">
import { ref, onMounted } from "vue";
import { productGet, productSend } from "@/api/product";
import * as settingsAPI from "@/api/settings";
import { filesize } from "@/utils";
const settings = ref<ISettings>(),
  status = ref<any>(),
  probeResult = ref<any>(),
  error = ref(""),
  message = ref(""),
  busy = ref(false);
async function load() {
  try {
    settings.value = await settingsAPI.get();
    status.value = await productGet("object-storage");
    error.value = "";
  } catch (e) {
    error.value = String(e);
  }
}
async function save() {
  busy.value = true;
  try {
    const fresh = await settingsAPI.get();
    fresh.objectStorage = settings.value!.objectStorage;
    await settingsAPI.update(fresh);
    message.value =
      "Backend settings saved. A service restart applies backend changes.";
    await load();
  } catch (e) {
    error.value = String(e);
  } finally {
    busy.value = false;
  }
}
async function probe() {
  busy.value = true;
  try {
    probeResult.value = await productSend("object-storage/test", {
      config: settings.value!.objectStorage,
    });
  } catch (e) {
    error.value = String(e);
  } finally {
    busy.value = false;
  }
}
onMounted(load);
</script>
