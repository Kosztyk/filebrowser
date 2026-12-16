<template>
  <p class="error" role="alert" v-if="error">{{ error }}</p>
  <section class="panel">
    <div class="row-head">
      <h2>Background jobs</h2>
      <button @click="load">Refresh</button>
    </div>
    <div class="toolbar">
      <label
        >State<select v-model="state" aria-label="State">
          <option value="">All states</option>
          <option
            v-for="s in [
              'queued',
              'running',
              'succeeded',
              'failed',
              'cancelled',
              'needs_review',
              'closed',
            ]"
            :key="s"
          >
            {{ s }}
          </option>
        </select></label
      ><label
        >Operation<select v-model="kind" aria-label="Operation">
          <option value="">All operations</option>
          <option v-for="k in kinds" :key="k">{{ k }}</option>
        </select></label
      >
    </div>
    <p class="empty" v-if="!filtered.length">No matching jobs.</p>
    <article class="item" v-for="j in pageJobs" :key="j.id">
      <div class="row-head">
        <h3>{{ j.kind }}</h3>
        <span
          class="badge"
          :class="{ good: j.state === 'succeeded', bad: j.state === 'failed' }"
          >{{ j.state }}</span
        >
      </div>
      <small>{{ localDate(j.created) }} · {{ j.phase }} · {{ j.id }}</small
      ><progress
        v-if="['running', 'queued'].includes(j.state)"
        :value="j.total ? j.completed : undefined"
        :max="j.total || undefined"
      />
      <p v-if="j.completed">
        {{ j.completed.toLocaleString()
        }}{{ j.total ? " / " + j.total.toLocaleString() : "" }} processed
      </p>
      <p v-if="j.message">{{ j.message }}</p>
      <div class="toolbar">
        <button
          v-if="
            ['queued', 'running'].includes(j.state) && j.phase !== 'publishing'
          "
          @click="control(j, 'cancel')"
        >
          Cancel</button
        ><button v-if="j.retryable" @click="control(j, 'retry')">Retry</button
        ><template v-if="j.state === 'needs_review'"
          ><p>
            Check the destination or external service before retrying. A lost
            response may have completed the operation.
          </p>
          <button
            v-if="
              ['convert', 'erugo'].includes(j.kind) && j.phase === 'submitting'
            "
            @click="review(j)"
          >
            I checked: retry submission
          </button></template
        ><button
          v-if="!['queued', 'running', 'closed'].includes(j.state)"
          @click="control(j, 'dismiss')"
        >
          Dismiss</button
        ><a
          v-if="j.kind === 'download' && j.state === 'succeeded'"
          :href="artifactURL(j.id)"
          >Download result</a
        ><a
          v-if="j.kind === 'erugo' && isWebLink(j.result?.url)"
          :href="j.result.url"
          target="_blank"
          rel="noopener noreferrer"
          >Open share</a
        >
      </div>
      <details v-if="j.result">
        <summary>Result details</summary>
        <pre>{{ JSON.stringify(j.result, null, 2) }}</pre>
      </details>
    </article>
    <div class="paging" v-if="filtered.length > 50">
      <button :disabled="page === 0" @click="page--">Previous</button
      ><span
        >{{ page * 50 + 1 }}–{{ Math.min((page + 1) * 50, filtered.length) }} of
        {{ filtered.length }}</span
      ><button :disabled="(page + 1) * 50 >= filtered.length" @click="page++">
        Next
      </button>
    </div>
  </section>
  <section class="panel">
    <h2>File activity</h2>
    <div class="toolbar">
      <label
        >Activity type<input
          v-model="activityKind"
          placeholder="All activity"
          @change="loadActivity(true)" /></label
      ><button @click="loadActivity(true)">Refresh activity</button>
    </div>
    <p class="empty" v-if="!events.length">No recorded activity yet.</p>
    <article class="item" v-for="e in events" :key="e.id">
      <div class="row-head">
        <strong>{{ e.kind.replaceAll("_", " ") }}</strong
        ><small>{{ localDate(e.at) }}</small>
      </div>
      <p v-if="e.path">
        {{ e.previous ? e.previous + " → " : "" }}{{ e.path }}
      </p>
      <p v-if="e.message">{{ e.message }}</p>
      <small v-if="e.jobId">Job {{ e.jobId }}</small>
    </article>
    <button v-if="next" @click="loadActivity(false)">Older activity</button>
  </section>
</template>
<script setup lang="ts">
import { isWebLink } from "@/utils/url";
import { ref, computed, onMounted, onBeforeUnmount, watch } from "vue";
import {
  listJobs,
  controlJob,
  artifactURL,
  type BackgroundJob,
} from "@/api/jobs";
import { productGet, localDate } from "@/api/product";
const jobs = ref<BackgroundJob[]>([]),
  error = ref(""),
  kind = ref(""),
  state = ref(""),
  page = ref(0),
  events = ref<any[]>([]),
  next = ref(""),
  activityKind = ref("");
let timer: number,
  pending = false,
  activityRequest = 0,
  browsingOlder = false,
  readingActivity = false;
const kinds = computed(() => [...new Set(jobs.value.map((j) => j.kind))]),
  filtered = computed(() =>
    jobs.value.filter(
      (j) =>
        (!state.value || j.state === state.value) &&
        (!kind.value || j.kind === kind.value)
    )
  ),
  pageJobs = computed(() =>
    filtered.value.slice(page.value * 50, (page.value + 1) * 50)
  );
watch([state, kind], () => (page.value = 0));
async function load() {
  if (pending) return;
  pending = true;
  try {
    jobs.value = await listJobs();
    error.value = "";
  } catch (e) {
    error.value = String(e);
  } finally {
    pending = false;
  }
}
async function loadActivity(reset: boolean) {
  const request = ++activityRequest;
  readingActivity = true;
  try {
    const r = await productGet(
      "activity?" +
        new URLSearchParams({
          cursor: reset ? "" : next.value,
          kind: activityKind.value,
        })
    );
    if (request !== activityRequest) return;
    browsingOlder = !reset;
    events.value = reset ? r.items : [...events.value, ...r.items];
    next.value = r.nextCursor;
  } catch (e) {
    if (request === activityRequest) error.value = String(e);
  } finally {
    if (request === activityRequest) readingActivity = false;
  }
}
async function control(j: BackgroundJob, action: string) {
  try {
    await controlJob(j.id, action);
    await load();
    await loadActivity(true);
  } catch (e) {
    error.value = String(e);
  }
}
function review(j: BackgroundJob) {
  if (
    window.confirm(
      "Confirm that the external service has no completed or running submission for this job."
    )
  )
    void control(j, "review_retry");
}
onMounted(() => {
  void load();
  void loadActivity(true);
  timer = window.setInterval(() => {
    if (document.hidden) return;
    void load();
    if (!browsingOlder && !readingActivity) void loadActivity(true);
  }, 3000);
});
onBeforeUnmount(() => clearInterval(timer));
</script>
