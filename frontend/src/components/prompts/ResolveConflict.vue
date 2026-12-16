<template>
  <div class="card floating">
    <div class="card-title">
      <h2>
        {{
          personalized
            ? $t("prompts.resolveConflict")
            : $t("prompts.replaceOrSkip")
        }}
      </h2>
    </div>

    <div class="card-content">
      <template v-if="isUploadAction">
        <p>
          Choose what happens to each existing file. Replaced contents are saved
          in version history. A changed destination stops the upload so you can
          compare it again.
        </p>
        <div class="upload-conflicts">
          <article v-for="item in conflict" :key="item.index">
            <h3>{{ item.name }}</h3>
            <div class="comparison">
              <div>
                <strong>Selected file</strong>
                <p>
                  {{ humanSize(item.origin.size) }} ·
                  {{ humanTime(item.origin.lastModified) }}
                </p>
              </div>
              <div>
                <strong>Current file</strong>
                <p>
                  {{ humanSize(item.dest.size) }} ·
                  {{ humanTime(item.dest.lastModified) }}
                </p>
                <small>{{ item.historyCount || 0 }} previous versions</small>
              </div>
            </div>
            <label
              >Action<select
                :value="choice(item)"
                @change="
                  choose(item, ($event.target as HTMLSelectElement).value)
                "
              >
                <option value="replace">
                  Replace and save previous contents
                </option>
                <option value="keep-both">Keep both with a new name</option>
                <option value="skip">Skip this upload</option>
              </select></label
            ><button class="button button--flat" @click="compare(item)">
              Compare text (up to 256 KiB)
            </button>
            <p v-if="compareErrors[item.index]" role="alert">
              {{ compareErrors[item.index] }}
            </p>
            <div class="comparison" v-if="comparisons[item.index]">
              <div>
                <strong>Selected file</strong>
                <pre>{{ comparisons[item.index].incoming }}</pre>
              </div>
              <div>
                <strong>Current file</strong>
                <pre>{{ comparisons[item.index].current }}</pre>
              </div>
            </div>
          </article>
        </div>
        <div class="result-buttons">
          <button @click="chooseAll('replace')">Replace all</button
          ><button @click="chooseAll('keep-both')">Keep both for all</button
          ><button @click="chooseAll('skip')">Skip all</button>
        </div>
      </template>
      <template v-else-if="personalized">
        <p v-if="!isUploadAction">
          {{ $t("prompts.singleConflictResolve") }}
        </p>
        <div class="conflict-list-container">
          <div>
            <p>
              <input
                @change="toogleCheckAll"
                type="checkbox"
                :checked="originAllChecked"
                value="origin"
              />
              {{
                !isUploadAction
                  ? $t("prompts.filesInOrigin")
                  : $t("prompts.uploadingFiles")
              }}
            </p>
            <p>
              <input
                @change="toogleCheckAll"
                type="checkbox"
                :checked="destAllChecked"
                value="dest"
              />
              {{ $t("prompts.filesInDest") }}
            </p>
          </div>
          <div>
            <template v-for="(item, index) in conflict" :key="index">
              <div class="conflict-file-name">
                <span>{{ item.name }}</span>

                <template v-if="item.checked.length == 2">
                  <span v-if="!isUploadAction" class="result-rename">
                    {{ $t("prompts.rename") }}
                  </span>
                  <span v-else class="result-error">
                    {{ $t("prompts.forbiddenError") }}
                  </span>
                </template>
                <span
                  v-else-if="
                    item.checked.length == 1 && item.checked[0] == 'origin'
                  "
                  class="result-override"
                >
                  {{ $t("prompts.override") }}
                </span>
                <span v-else class="result-skip">
                  {{ $t("prompts.skip") }}
                </span>
              </div>
              <div>
                <input v-model="item.checked" type="checkbox" value="origin" />
                <div>
                  <p class="conflict-file-value">
                    {{ humanTime(item.origin.lastModified) }}
                  </p>
                  <p class="conflict-file-value">
                    {{ humanSize(item.origin.size) }}
                  </p>
                </div>
              </div>
              <div>
                <input v-model="item.checked" type="checkbox" value="dest" />
                <div>
                  <p class="conflict-file-value">
                    {{ humanTime(item.dest.lastModified) }}
                  </p>
                  <p class="conflict-file-value">
                    {{ humanSize(item.dest.size) }}
                  </p>
                </div>
              </div>
            </template>
          </div>
        </div>
      </template>
      <template v-else>
        <p>
          {{ $t("prompts.fastConflictResolve", { count: conflict.length }) }}
        </p>

        <div class="result-buttons">
          <button @click="(e) => resolve(e, ['origin'])">
            <i class="material-icons">done_all</i>
            {{ $t("buttons.overrideAll") }}
          </button>
          <button
            v-if="!isUploadAction"
            @click="(e) => resolve(e, ['origin', 'dest'])"
          >
            <i class="material-icons">folder_copy</i>
            {{ $t("buttons.renameAll") }}
          </button>
          <button @click="(e) => resolve(e, ['dest'])">
            <i class="material-icons">undo</i>
            {{ $t("buttons.skipAll") }}
          </button>
          <button @click="(e) => resume(e)">
            <i class="material-icons">replay</i>
            {{ $t("buttons.resumeTransfer") }}
            <span class="info-tooltip" @click.stop="() => {}">
              <i class="material-icons info-icon">info_outline</i>
              <span class="info-tooltip-text">
                {{ $t("buttons.resumeTransferTooltip") }}
              </span>
            </span>
          </button>
          <button @click="personalized = true">
            <i class="material-icons">checklist</i>
            {{ $t("buttons.singleDecision") }}
          </button>
        </div>
      </template>
    </div>

    <div class="card-action" style="display: flex; justify-content: end">
      <div>
        <button
          class="button button--flat button--grey"
          @click="close"
          :aria-label="$t('buttons.cancel')"
          :title="$t('buttons.cancel')"
          tabindex="4"
        >
          {{ $t("buttons.cancel") }}
        </button>
        <button
          v-if="personalized || isUploadAction"
          id="focus-prompt"
          class="button button--flat"
          @click="confirm"
          :aria-label="$t('buttons.ok')"
          :title="$t('buttons.ok')"
          tabindex="1"
        >
          {{ $t("buttons.ok") }}
        </button>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, ref } from "vue";
import { useLayoutStore } from "@/stores/layout";
import { filesize } from "@/utils";
import dayjs from "dayjs";
import { productGet } from "@/api/product";
import { encodePath } from "@/utils/url";

const layoutStore = useLayoutStore();
const { currentPrompt } = layoutStore;

const conflict = ref<ConflictingResource[]>(currentPrompt?.props.conflict);

const isUploadAction = ref<boolean | undefined>(
  currentPrompt?.props.isUploadAction
);

const personalized = ref(false);
const comparisons = ref<Record<number, { incoming: string; current: string }>>(
    {}
  ),
  compareErrors = ref<Record<number, string>>({});
const choice = (item: ConflictingResource) =>
  item.checked.length === 2
    ? "keep-both"
    : item.checked.includes("origin")
      ? "replace"
      : "skip";
function choose(item: ConflictingResource, choice: string) {
  item.checked =
    choice === "keep-both"
      ? ["origin", "dest"]
      : choice === "replace"
        ? ["origin"]
        : ["dest"];
}
function chooseAll(value: string) {
  for (const item of conflict.value) choose(item, value);
}
function confirm(event: Event) {
  currentPrompt?.confirm(event, conflict.value);
}
async function compare(item: ConflictingResource) {
  try {
    if (!item.entry?.file || item.entry.file.size > 256 * 1024)
      throw new Error("Text comparison is limited to 256 KiB per file");
    const context = await productGet(
      "conflicts" + encodePath(item.name) + "?text=true"
    );
    if (context.text === undefined)
      throw new Error(
        context.comparison || "This file is not available as text"
      );
    const incoming = await item.entry.file.text();
    if (incoming.includes("\0"))
      throw new Error("Binary content cannot be compared as text");
    comparisons.value[item.index] = { incoming, current: context.text };
    item.version = context.version;
    item.entry.expectedVersion = context.version;
    item.dest = { size: context.size, lastModified: context.modified };
    compareErrors.value[item.index] = "";
  } catch (e) {
    compareErrors.value[item.index] = String(e);
  }
}

const originAllChecked = computed(() => {
  for (const item of conflict.value) {
    if (!item.checked.includes("origin")) return false;
  }

  return true;
});

const destAllChecked = computed(() => {
  for (const item of conflict.value) {
    if (!item.checked.includes("dest")) return false;
  }

  return true;
});

const close = () => {
  layoutStore.closeHovers();
};

const humanSize = (size: number | undefined) => {
  return size == undefined ? "Unknown size" : filesize(size);
};

const humanTime = (modified: string | number | undefined) => {
  if (modified == undefined) return "Unknown date";

  return dayjs(modified).format("L LT");
};

const resume = (event: Event) => {
  conflict.value.forEach((item) => {
    if (item.isSmallerOnServer) {
      item.checked = ["origin"];
    } else {
      item.checked = ["dest"];
    }
  });
  currentPrompt?.confirm(event, conflict.value);
};

const resolve = (event: Event, result: Array<"origin" | "dest">) => {
  for (const item of conflict.value) {
    item.checked = result;
  }
  currentPrompt?.confirm(event, conflict.value);
};

const toogleCheckAll = (e: Event) => {
  const target = e.currentTarget as HTMLInputElement;
  const value = target.value as "origin" | "dest" | "both";
  const checked = target.checked;

  for (const item of conflict.value) {
    if (value == "both") {
      item.checked = ["origin", "dest"];
    } else {
      if (!item.checked.includes(value)) {
        if (checked) {
          item.checked.push(value);
        }
      } else {
        if (!checked) {
          item.checked = value == "dest" ? ["origin"] : ["dest"];
        }
      }
    }
  }
};
</script>
<style scoped>
.upload-conflicts {
  max-height: 60vh;
  overflow: auto;
}
.upload-conflicts article {
  padding: 1em 0;
  border-bottom: 1px solid var(--divider);
}
.upload-conflicts h3 {
  overflow-wrap: anywhere;
}
.upload-conflicts select {
  padding: 0.5em;
  background: var(--surfacePrimary);
  color: var(--textSecondary);
  border: 1px solid var(--borderPrimary);
  margin: 0.5em;
}
.comparison {
  display: grid;
  grid-template-columns: 1fr 1fr;
  gap: 1em;
}
.comparison pre {
  max-height: 15em;
  overflow: auto;
  white-space: pre-wrap;
  word-break: break-word;
  background: var(--surfaceSecondary);
  padding: 0.7em;
}
@media (max-width: 650px) {
  .comparison {
    grid-template-columns: 1fr;
  }
}

.conflict-list-container {
  max-height: 300px;
  overflow: auto;
}

.conflict-list-container > div {
  display: grid;
  grid-template-columns: 1fr 1fr;
  border-bottom: solid 1px var(--textPrimary);
  gap: 0.5rem 0.25rem;
}

.conflict-list-container > div:last-child {
  border-bottom: none;
}

.conflict-list-container > div > div {
  display: flex;
  align-items: center;
  gap: 0.5rem;
}

.conflict-file-name {
  grid-column: 1 / -1;
  color: var(--textPrimary);
  font-size: 0.8rem;
  display: flex;
  justify-content: space-between;
  padding: 0.5rem 0.25rem;
}

.conflict-file-value {
  color: var(--textPrimary);
  font-size: 0.9rem;
  margin: 0;
}

.result-rename,
.result-override,
.result-error,
.result-skip {
  font-size: 0.75rem;
  line-height: 0.75rem;
  border-radius: 0.75rem;
  padding: 0.15rem 0.5rem;
}

.result-override {
  background-color: var(--input-green);
}

.result-error {
  background-color: var(--icon-red);
}
.result-rename {
  background-color: var(--icon-orange);
}
.result-skip {
  background-color: var(--icon-blue);
}

.result-buttons > button {
  padding: 0.75rem;
  color: var(--textPrimary);
  margin: 0.25rem 0;
  display: flex;
  justify-content: start;
  align-items: center;
  gap: 0.5rem;
  background: transparent;
  border: solid 1px transparent;
  width: 100%;
  transition: all ease-in-out 200ms;
  cursor: pointer;
  border-radius: 0.25rem;
}

.result-buttons > button:hover {
  border: solid 1px var(--icon-blue);
}

.info-tooltip {
  position: relative;
  display: inline-flex;
  align-items: center;
}

.info-icon {
  font-size: 1rem;
  color: var(--icon-blue);
  cursor: help;
}

.info-tooltip-text {
  visibility: hidden;
  opacity: 0;
  position: absolute;
  bottom: 100%;
  left: 50%;
  transform: translateX(-50%);
  background-color: var(--surfacePrimary, #333);
  color: var(--textPrimary, #fff);
  font-size: 0.75rem;
  line-height: 1.3;
  padding: 0.5rem 0.75rem;
  border-radius: 0.25rem;
  width: 220px;
  text-align: center;
  box-shadow: 0 2px 8px rgba(0, 0, 0, 0.2);
  transition: opacity 200ms ease-in-out;
  z-index: 10;
  pointer-events: none;
}

.info-tooltip:hover .info-tooltip-text {
  visibility: visible;
  opacity: 1;
}
</style>
