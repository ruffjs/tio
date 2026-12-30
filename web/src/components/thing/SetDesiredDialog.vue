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
        <span class="dialog-header-title">{{ t('things.setDesired') }}</span>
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
    <div class="desired-guide">{{ t('things.desiredGuide') }}</div>

    <div class="desired-head">
      <span class="desired-label">{{ t('things.desiredState') }}</span>
      <div class="desired-actions">
        <el-button
          v-if="hasCurrentDesired"
          link
          type="primary"
          size="small"
          @click="loadCurrentDesired"
        >
          {{ t('things.loadCurrentDesired') }}
        </el-button>
        <el-button
          v-if="hasCurrentReported"
          link
          type="primary"
          size="small"
          @click="loadFromReported"
        >
          {{ t('things.loadFromReported') }}
        </el-button>
        <el-button
          v-if="!hasCurrentDesired && !hasCurrentReported"
          link
          type="primary"
          size="small"
          @click="insertExample"
        >
          {{ t('things.insertExample') }}
        </el-button>
        <el-button link size="small" @click="desiredText = '{}'">
          {{ t('common.clear') }}
        </el-button>
      </div>
    </div>

    <JSONEditor
      v-model="desiredText"
      v-model:has-error="hasJSONError"
      class="desired-json-editor"
    />

    <div class="desired-version-row">
      <el-switch v-model="checkVersion" size="small" />
      <span class="version-label">{{ t('things.versionCheck') }}</span>
      <span class="version-hint">
        {{ checkVersion ? `version = ${currentVersion || 0}` : t('things.versionCheckHint') }}
      </span>
    </div>
    </template>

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
        <el-button
          type="primary"
          :loading="submitting"
          :disabled="hasJSONError"
          @click="handleSubmit"
        >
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
import { setShadowDesired } from "@/apis";
import JSONEditor from "@/components/common/JSONEditor.vue";
import ApiRequestPreview from "@/components/thing/ApiRequestPreview.vue";
import { genClientToken } from "@/utils/generators";
import { notifyThingStateChange, TSCE_HTTP } from "@/utils/event";

const emit = defineEmits(["close", "done"]);
const props = defineProps({
  visible: Boolean,
  thingId: {
    type: String,
    required: true,
  },
  currentDesired: {
    type: Object,
    default: null,
  },
  initialDesired: {
    type: Object,
    default: null,
  },
  currentReported: {
    type: Object,
    default: null,
  },
  currentVersion: {
    type: Number,
    default: 0,
  },
});

const { t } = useI18n();
const submitting = ref(false);
const mode = ref("form");
const apiResponse = ref(null);
const hasJSONError = ref(false);
const desiredText = ref("{}");
const checkVersion = ref(false);
const previewToken = ref(genClientToken());

const apiPath = computed(
  () =>
    `/api/v1/things/${encodeURIComponent(props.thingId)}/shadows/default/state/desired`
);

const apiBody = computed(() => {
  let desired = {};
  try {
    const trimmed = String(desiredText.value || "{}").trim();
    const parsed = trimmed ? JSON.parse(trimmed) : {};
    desired = parsed && typeof parsed === "object" && !Array.isArray(parsed) ? parsed : {};
  } catch (_err) {
    desired = {};
  }
  return {
    clientToken: previewToken.value,
    state: { desired },
    version: checkVersion.value ? Number(props.currentVersion || 0) : 0,
  };
});

const hasCurrentDesired = computed(
  () => Boolean(props.currentDesired && Object.keys(props.currentDesired).length > 0)
);
const hasCurrentReported = computed(
  () => Boolean(props.currentReported && Object.keys(props.currentReported).length > 0)
);

const loadCurrentDesired = () => {
  desiredText.value = JSON.stringify(props.currentDesired || {}, null, 2);
};

const loadFromReported = () => {
  desiredText.value = JSON.stringify(props.currentReported || {}, null, 2);
};

const insertExample = () => {
  desiredText.value = JSON.stringify({ targetTemp: 26, mode: "auto" }, null, 2);
};

watch(
  () => [props.visible, props.initialDesired],
  ([visible]) => {
    if (!visible) return;
    mode.value = "form";
    apiResponse.value = null;
    previewToken.value = genClientToken();
    desiredText.value = props.initialDesired
      ? JSON.stringify(props.initialDesired, null, 2)
      : "{}";
    hasJSONError.value = false;
    checkVersion.value = false;
  },
  { immediate: true }
);

const handleSubmit = async () => {
  let parsed;
  try {
    parsed = JSON.parse(String(desiredText.value || "{}").trim() || "{}");
  } catch (_err) {
    ElMessage.warning(t("things.invalidJsonValue"));
    return;
  }
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
    ElMessage.warning(t("things.desiredMustBeObject"));
    return;
  }

  submitting.value = true;
  const startedAt = performance.now();
  try {
    const res = await setShadowDesired(props.thingId, {
      clientToken: previewToken.value,
      state: {
        desired: parsed,
      },
      version: checkVersion.value ? Number(props.currentVersion || 0) : 0,
    });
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
      console.error("set desired failed", error);
    }
  } finally {
    previewToken.value = genClientToken();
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

.desired-guide {
  margin-bottom: 12px;
  padding: 8px 10px;
  border-left: 3px solid var(--tio-accent);
  border-radius: 4px;
  background: var(--tio-surface-soft);
  color: var(--tio-muted);
  font-size: 12px;
  line-height: 1.5;
}

.desired-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  margin-bottom: 8px;
}

.desired-label {
  color: var(--tio-text-strong);
  font-size: 12px;
  font-weight: 650;
}

.desired-actions {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;

  .el-button + .el-button {
    margin-left: 0;
  }
}

.desired-json-editor {
  height: 240px;
}

.desired-version-row {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
  margin-top: 12px;
}

.version-label {
  color: var(--tio-text);
  font-size: 12px;
  font-weight: 600;
}

.version-hint {
  color: var(--tio-muted);
  font-size: 12px;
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
  .desired-json-editor {
    height: 200px;
  }

  .dialog-footer {
    .el-button {
      flex: 1;
    }
  }
}
</style>

<style lang="scss">
.desired-json-editor .jse-main {
  height: 100%;
  min-height: 200px;
  max-height: 280px;
}

@media (max-width: 640px) {
  .desired-json-editor .jse-text-mode .cm-gutters {
    display: none !important;
  }
}
</style>
