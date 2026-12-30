<template>
  <el-dialog
    :model-value="visible"
    width="500px"
    append-to-body
    destroy-on-close
    @close="emit('close')"
  >
    <template #header>
      <div class="dialog-header-row">
        <span class="dialog-header-title">{{ t('things.setTags') }}</span>
        <div class="dialog-mode-switch" role="tablist">
          <button
            type="button"
            role="tab"
            :aria-selected="mode === 'form'"
            :class="{ 'is-active': mode === 'form' }"
            @click="mode = 'form'"
          >
            {{ t('things.modeForm') }}
          </button>
          <button
            type="button"
            role="tab"
            :aria-selected="mode === 'api'"
            :class="{ 'is-active': mode === 'api' }"
            @click="mode = 'api'"
          >
            {{ t('things.modeApi') }}
          </button>
        </div>
      </div>
    </template>

    <div v-if="mode === 'form'" class="tags-editor">
      <div v-for="(row, index) in rows" :key="index" class="tag-row">
        <el-input
          v-model="row.key"
          class="tag-key"
          :placeholder="t('things.tagKey')"
          clearable
        />
        <el-select v-model="row.type" class="tag-type" :aria-label="t('things.tagType')">
          <el-option value="string" label="String" />
          <el-option value="number" label="Number" />
          <el-option value="boolean" label="Boolean" />
          <el-option value="json" label="JSON" />
        </el-select>
        <div class="tag-value">
          <el-switch
            v-if="row.type === 'boolean'"
            v-model="row.boolValue"
            inline-prompt
            active-text="true"
            inactive-text="false"
          />
          <el-input
            v-else-if="row.type === 'json'"
            v-model="row.value"
            type="textarea"
            :autosize="{ minRows: 2, maxRows: 6 }"
            placeholder="{}"
            class="tag-json-input"
          />
          <el-input
            v-else
            v-model="row.value"
            :inputmode="row.type === 'number' ? 'decimal' : 'text'"
            :placeholder="t('things.tagValue')"
            clearable
          />
        </div>
        <el-button
          v-if="rows.length > 1"
          class="tag-remove"
          icon="Delete"
          link
          type="danger"
          :aria-label="t('common.delete')"
          @click="removeRow(index)"
        />
      </div>

      <el-button class="tag-add-btn" icon="Plus" link type="primary" @click="addRow">
        {{ t('things.addTagRow') }}
      </el-button>
    </div>

    <ApiRequestPreview
      v-else
      method="PUT"
      :path="apiPath"
      :body="apiBody"
      :response="apiResponse"
    />

    <template #footer>
      <div class="dialog-footer">
        <el-button @click="emit('close')">{{ t('common.cancel') }}</el-button>
        <el-button type="primary" :loading="submitting" @click="handleSubmit">
          {{ mode === 'api' ? t('things.sendRequest') : t('common.confirm') }}
        </el-button>
      </div>
    </template>
  </el-dialog>
</template>

<script setup>
import { computed, ref, watch } from "vue";
import { ElMessage } from "element-plus";
import { useI18n } from "vue-i18n";
import { setShadowTags } from "@/apis";
import ApiRequestPreview from "@/components/thing/ApiRequestPreview.vue";
import { notifyThingStateChange, TSCE_HTTP } from "@/utils/event";

const emit = defineEmits(["close", "done"]);
const props = defineProps({
  visible: Boolean,
  thingId: {
    type: String,
    required: true,
  },
  initialTag: {
    type: Object,
    default: null,
  },
});

const { t } = useI18n();
const submitting = ref(false);
const mode = ref("form");
const apiResponse = ref(null);
const rows = ref([]);

const apiPath = computed(
  () => `/api/v1/things/${encodeURIComponent(props.thingId)}/shadows/tags`
);

const buildTagsPayloadPreview = () => {
  const tags = {};
  for (const row of rows.value) {
    const key = String(row.key || "").trim();
    if (!key) continue;
    if (row.type === "boolean") {
      tags[key] = Boolean(row.boolValue);
    } else if (row.type === "number") {
      const trimmed = String(row.value).trim();
      const num = Number(trimmed);
      tags[key] = trimmed && !Number.isNaN(num) ? num : trimmed;
    } else if (row.type === "json") {
      try {
        tags[key] = JSON.parse(String(row.value).trim() || "null");
      } catch (_err) {
        tags[key] = String(row.value);
      }
    } else {
      tags[key] = String(row.value);
    }
  }
  return tags;
};

const apiBody = computed(() => ({ tags: buildTagsPayloadPreview() }));

const makeEmptyRow = () => ({
  key: "",
  type: "string",
  value: "",
  boolValue: true,
});

const makeRowFromTag = (tag) => {
  const raw = tag.value;
  if (typeof raw === "boolean") {
    return { key: tag.key, type: "boolean", value: "", boolValue: raw };
  }
  if (typeof raw === "number") {
    return { key: tag.key, type: "number", value: String(raw), boolValue: true };
  }
  if (typeof raw === "object") {
    return {
      key: tag.key,
      type: "json",
      value: JSON.stringify(raw, null, 2),
      boolValue: true,
    };
  }
  return {
    key: tag.key,
    type: "string",
    value: raw == null ? "" : String(raw),
    boolValue: true,
  };
};

watch(
  () => [props.visible, props.initialTag],
  () => {
    if (!props.visible) return;
    mode.value = "form";
    apiResponse.value = null;
    if (props.initialTag?.key) {
      rows.value = [makeRowFromTag(props.initialTag)];
    } else {
      rows.value = [makeEmptyRow()];
    }
  },
  { immediate: true }
);

const addRow = () => {
  rows.value.push(makeEmptyRow());
};

const removeRow = (index) => {
  rows.value.splice(index, 1);
};

const handleSubmit = async () => {
  const payload = {};
  let hasKey = false;

  for (const row of rows.value) {
    const key = row.key.trim();
    if (!key) continue;
    hasKey = true;

    if (row.type === "boolean") {
      payload[key] = Boolean(row.boolValue);
    } else if (row.type === "number") {
      const trimmed = String(row.value).trim();
      const num = Number(trimmed);
      if (!trimmed || Number.isNaN(num)) {
        ElMessage.warning(`${key}: ${t("things.invalidNumberValue")}`);
        return;
      }
      payload[key] = num;
    } else if (row.type === "json") {
      try {
        payload[key] = JSON.parse(String(row.value).trim() || "null");
      } catch (_err) {
        ElMessage.warning(`${key}: ${t("things.invalidJsonValue")}`);
        return;
      }
    } else {
      payload[key] = String(row.value);
    }
  }

  if (!hasKey) {
    ElMessage.warning(t("things.tagKeyRequired"));
    return;
  }

  submitting.value = true;
  const startedAt = performance.now();
  try {
    const res = await setShadowTags(props.thingId, payload);
    const elapsedMs = Math.round(performance.now() - startedAt);
    notifyThingStateChange(props.thingId, TSCE_HTTP, { method: "put" });
    emit("done");
    if (mode.value === "api") {
      apiResponse.value = {
        ok: true,
        elapsedMs,
        text: JSON.stringify(res ?? { code: 200 }, null, 2),
      };
    } else {
      ElMessage.success(t("common.success"));
      emit("close");
    }
  } catch (error) {
    const elapsedMs = Math.round(performance.now() - startedAt);
    if (mode.value === "api") {
      const errPayload =
        error?.response?.data ??
        (error instanceof Error ? { error: error.message } : error);
      apiResponse.value = {
        ok: false,
        elapsedMs,
        text: JSON.stringify(errPayload, null, 2),
      };
    } else {
      console.error("set tags failed", error);
    }
  } finally {
    submitting.value = false;
  }
};
</script>

<style scoped lang="scss">
.dialog-header-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding-right: 28px;
}

.dialog-header-title {
  color: var(--tio-text-strong);
  font-size: 16px;
  font-weight: 600;
  line-height: 1.3;
}

.dialog-mode-switch {
  display: inline-flex;
  padding: 2px;
  border: 1px solid var(--tio-border);
  border-radius: var(--tio-radius);
  background: var(--tio-surface-soft);
  flex: 0 0 auto;

  button {
    padding: 2px 9px;
    border: 0;
    border-radius: 4px;
    background: transparent;
    color: var(--tio-muted);
    font-size: 12px;
    font-weight: 600;
    cursor: pointer;
    transition: background-color 0.15s ease, color 0.15s ease;

    &.is-active {
      background: var(--tio-surface);
      color: var(--tio-text-strong);
    }
  }
}

.tags-editor {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.tag-row {
  display: grid;
  grid-template-columns: minmax(0, 1fr) 98px minmax(0, 1.2fr) auto;
  align-items: start;
  gap: 8px;
}

.tag-value {
  display: flex;
  align-items: center;
  min-height: 32px;
  min-width: 0;

  > .el-input,
  > .el-textarea {
    width: 100%;
  }
}

.tag-json-input :deep(textarea) {
  font-family: var(--tio-mono);
  font-size: 12px;
}

.tag-remove {
  height: 32px;
  padding: 0 4px;
}

.tag-add-btn {
  align-self: flex-start;
}

.dialog-footer {
  display: flex;
  justify-content: flex-end;
  gap: 8px;

  .el-button + .el-button {
    margin-left: 0;
  }
}

@media (max-width: 640px) {
  .tag-row {
    grid-template-columns: minmax(0, 1fr) 96px auto;
  }

  .tag-row + .tag-row {
    padding-top: 10px;
    border-top: 1px dashed var(--tio-border);
  }

  .tag-key {
    grid-column: 1;
    grid-row: 1;
  }

  .tag-type {
    grid-column: 2;
    grid-row: 1;
  }

  .tag-remove {
    grid-column: 3;
    grid-row: 1;
  }

  .tag-value {
    grid-column: 1 / -1;
    grid-row: 2;
  }

  .dialog-footer {
    .el-button {
      flex: 1;
    }
  }
}
</style>
