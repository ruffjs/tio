<template>
  <el-dialog
    :model-value="visible"
    :title="t('things.setDesired')"
    width="560px"
    append-to-body
    destroy-on-close
    @close="emit('close')"
  >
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

    <template #footer>
      <div class="dialog-footer">
        <el-button @click="emit('close')">{{ t('common.cancel') }}</el-button>
        <el-button
          type="primary"
          :loading="submitting"
          :disabled="hasJSONError"
          @click="handleSubmit"
        >
          {{ t('common.confirm') }}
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
const hasJSONError = ref(false);
const desiredText = ref("{}");
const checkVersion = ref(false);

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
  try {
    await setShadowDesired(props.thingId, {
      clientToken: genClientToken(),
      state: {
        desired: parsed,
      },
      version: checkVersion.value ? Number(props.currentVersion || 0) : 0,
    });
    notifyThingStateChange(props.thingId, TSCE_HTTP, { method: "put" });
    ElMessage.success(t("common.success"));
    emit("done");
    emit("close");
  } catch (error) {
    console.error("set desired failed", error);
  } finally {
    submitting.value = false;
  }
};
</script>

<style scoped lang="scss">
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
