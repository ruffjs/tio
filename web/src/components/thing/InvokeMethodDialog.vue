<template>
  <el-dialog
    :model-value="visible"
    width="560px"
    append-to-body
    destroy-on-close
    @close="emit('close')"
  >
    <template #header>
      <div class="dialog-header-row">
        <span class="dialog-header-title">{{ t('things.requestDirectMethod') }}</span>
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

    <template v-if="mode === 'form'">
    <el-form
      :model="form"
      label-position="top"
      class="invoke-form"
      @submit.prevent="handleSubmit"
    >
      <el-form-item :label="t('things.methodName')" required>
        <el-input
          v-model="form.name"
          :placeholder="t('things.methodNamePlaceholder')"
          clearable
          @keyup.enter="handleSubmit"
        />
        <div v-if="recentMethods.length" class="recent-methods">
          <span class="recent-label">{{ t('things.recentMethods') }}:</span>
          <button
            v-for="name in recentMethods"
            :key="name"
            type="button"
            class="recent-chip"
            @click="form.name = name"
          >
            {{ name }}
          </button>
        </div>
      </el-form-item>

      <el-form-item :label="t('things.respTimeout')" class="resp-timeout-item">
        <el-input-number
          v-model="form.respTimeout"
          :min="0"
          :max="300"
          controls-position="right"
        />
      </el-form-item>

      <el-form-item :label="t('things.methodData')">
        <JSONEditor
          v-model="form.data"
          v-model:has-error="hasJSONError"
          class="invoke-json-editor"
        />
      </el-form-item>
    </el-form>

    <div v-if="result" class="invoke-result">
      <div class="invoke-result-head">
        <el-tag size="small" effect="plain" :type="result.ok ? 'success' : 'danger'">
          {{ result.ok ? 'OK' : 'Error' }}
        </el-tag>
        <span class="invoke-elapsed">{{ result.elapsedMs }} ms</span>
      </div>
      <pre class="invoke-result-body">{{ result.text }}</pre>
    </div>
    </template>

    <ApiRequestPreview
      v-else
      method="POST"
      :path="apiPath"
      :body="apiBody"
      :response="result"
    />

    <template #footer>
      <div class="dialog-footer">
        <el-button @click="emit('close')">{{ t('common.cancel') }}</el-button>
        <el-button
          type="primary"
          :loading="submitting"
          :disabled="hasJSONError || !form.name.trim()"
          @click="handleSubmit"
        >
          {{ mode === 'api' ? t('things.sendRequest') : t('things.invoke') }}
        </el-button>
      </div>
    </template>
  </el-dialog>
</template>

<script setup>
import { computed, reactive, ref, watch } from "vue";
import { ElMessage } from "element-plus";
import { useI18n } from "vue-i18n";
import { invokeDirectMethod } from "@/apis";
import JSONEditor from "@/components/common/JSONEditor.vue";
import ApiRequestPreview from "@/components/thing/ApiRequestPreview.vue";
import { notifyThingStateChange, TSCE_HTTP } from "@/utils/event";

const RECENT_KEY = "$tiopg/recent-methods";
const MAX_RECENT = 6;

const emit = defineEmits(["close", "done"]);
const props = defineProps({
  visible: Boolean,
  thingId: {
    type: String,
    required: true,
  },
});

const { t } = useI18n();
const submitting = ref(false);
const mode = ref("form");
const hasJSONError = ref(false);
const recentMethods = ref([]);
const result = ref(null);
const form = reactive({
  name: "",
  respTimeout: 10,
  data: "{}",
});

const apiPath = computed(() => {
  const name = form.name.trim();
  const seg = name ? encodeURIComponent(name) : "{methodName}";
  return `/api/v1/things/${encodeURIComponent(props.thingId)}/methods/${seg}`;
});

const apiBody = computed(() => {
  let data = {};
  try {
    const trimmed = String(form.data || "").trim();
    data = trimmed ? JSON.parse(trimmed) : {};
  } catch (_err) {
    data = {};
  }
  return {
    respTimeout: Number(form.respTimeout || 0),
    data,
  };
});

const loadRecentMethods = () => {
  try {
    const raw = JSON.parse(localStorage.getItem(RECENT_KEY) || "[]");
    recentMethods.value = Array.isArray(raw) ? raw.slice(0, MAX_RECENT) : [];
  } catch (_err) {
    recentMethods.value = [];
  }
};

const saveRecentMethod = (name) => {
  const next = [name, ...recentMethods.value.filter((item) => item !== name)].slice(0, MAX_RECENT);
  recentMethods.value = next;
  try {
    localStorage.setItem(RECENT_KEY, JSON.stringify(next));
  } catch (_err) {
    // ignore storage errors
  }
};

watch(
  () => props.visible,
  (visible) => {
    if (!visible) return;
    loadRecentMethods();
    mode.value = "form";
    result.value = null;
    hasJSONError.value = false;
    form.name = "";
    form.respTimeout = 10;
    form.data = "{}";
  },
  { immediate: true }
);

const handleSubmit = async () => {
  const name = form.name.trim();
  if (!name) {
    ElMessage.warning(t("things.methodNameRequired"));
    return;
  }
  let data = {};
  try {
    const trimmed = String(form.data || "").trim();
    data = trimmed ? JSON.parse(trimmed) : {};
  } catch (_err) {
    ElMessage.warning(t("things.invalidJsonValue"));
    return;
  }

  saveRecentMethod(name);
  submitting.value = true;
  const startedAt = performance.now();
  try {
    const res = await invokeDirectMethod(props.thingId, name, {
      respTimeout: Number(form.respTimeout || 0),
      data,
    });
    const elapsedMs = Math.round(performance.now() - startedAt);
    result.value = {
      ok: true,
      elapsedMs,
      text: JSON.stringify(res, null, 2),
    };
    notifyThingStateChange(props.thingId, TSCE_HTTP, { method: "post" });
    emit("done");
  } catch (error) {
    const elapsedMs = Math.round(performance.now() - startedAt);
    const errPayload =
      error?.response?.data ??
      (error instanceof Error ? { error: error.message } : error);
    result.value = {
      ok: false,
      elapsedMs,
      text: JSON.stringify(errPayload, null, 2),
    };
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

.invoke-form {
  :deep(.el-form-item) {
    margin-bottom: 14px;
  }

  :deep(.el-form-item__label) {
    margin-bottom: 6px;
    font-size: 12px;
    font-weight: 650;
    line-height: 1.2;
  }
}

.recent-methods {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
  margin-top: 8px;
}

.recent-label {
  color: var(--tio-muted);
  font-size: 12px;
}

.recent-chip {
  padding: 2px 8px;
  border: 1px solid var(--tio-border);
  border-radius: 999px;
  background: var(--tio-surface-soft);
  color: var(--tio-text);
  font-family: var(--tio-mono);
  font-size: 11px;
  line-height: 1.4;
  cursor: pointer;

  &:hover {
    border-color: var(--tio-accent);
    color: var(--tio-link);
  }
}

.resp-timeout-item {
  :deep(.el-input-number) {
    width: 140px;
  }
}

.invoke-json-editor {
  height: 180px;
}

.invoke-result {
  margin-top: 4px;
  border: 1px solid var(--tio-border);
  border-radius: var(--tio-radius);
  background: var(--tio-surface-soft);
  overflow: hidden;
}

.invoke-result-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding: 6px 10px;
  border-bottom: 1px solid var(--tio-border);
}

.invoke-elapsed {
  color: var(--tio-muted);
  font-family: var(--tio-mono);
  font-size: 12px;
}

.invoke-result-body {
  margin: 0;
  padding: 10px;
  max-height: 220px;
  overflow: auto;
  color: var(--tio-text);
  font-family: var(--tio-mono);
  font-size: 12px;
  line-height: 1.45;
  white-space: pre-wrap;
  word-break: break-all;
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
  .resp-timeout-item {
    :deep(.el-input-number) {
      width: 100%;
    }
  }

  .invoke-json-editor {
    height: 160px;
  }

  .dialog-footer {
    .el-button {
      flex: 1;
    }
  }
}
</style>

<style lang="scss">
.invoke-json-editor .jse-main {
  height: 100%;
  min-height: 160px;
  max-height: 220px;
}

@media (max-width: 640px) {
  .invoke-json-editor .jse-text-mode .cm-gutters {
    display: none !important;
  }
}
</style>
