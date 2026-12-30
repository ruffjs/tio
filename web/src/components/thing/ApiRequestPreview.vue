<template>
  <div class="api-preview">
    <div class="api-preview-bar">
      <div class="api-preview-endpoint">
        <span class="api-method-badge" :class="`is-${method.toLowerCase()}`">{{ method }}</span>
        <code class="api-path">{{ path }}</code>
      </div>
      <el-button size="small" plain icon="CopyDocument" @click="copyCurl">
        {{ t('things.copyCurl') }}
      </el-button>
    </div>

    <div class="api-preview-section">
      <div class="api-preview-label">{{ t('things.requestBody') }}</div>
      <div class="api-preview-box">
        <JSONEditor
          :model-value="bodyJson"
          mode="text"
          read-only
          class="api-preview-json"
        />
      </div>
    </div>

    <div v-if="response" class="api-preview-section">
      <div class="api-preview-resp-head">
        <el-tag size="small" effect="plain" :type="response.ok ? 'success' : 'danger'">
          {{ response.ok ? 'OK' : 'Error' }}
        </el-tag>
        <span class="api-elapsed">{{ response.elapsedMs }} ms</span>
      </div>
      <div class="api-preview-box is-resp">
        <JSONEditor
          :model-value="response.text"
          mode="text"
          read-only
          class="api-preview-json"
        />
      </div>
    </div>
  </div>
</template>

<script setup>
import { computed } from "vue";
import { useStore } from "vuex";
import { ElMessage } from "element-plus";
import { useI18n } from "vue-i18n";
import { getUri } from "@/apis";
import JSONEditor from "@/components/common/JSONEditor.vue";

const props = defineProps({
  method: {
    type: String,
    default: "POST",
  },
  path: {
    type: String,
    required: true,
  },
  body: {
    type: [Object, String],
    default: null,
  },
  response: {
    type: Object,
    default: null,
  },
});

const store = useStore();
const { t } = useI18n();
const authHeader = computed(() => store.state.user.auth || "");

const fullUrl = computed(() => {
  const base = String(getUri() || "").trim().replace(/\/+$/, "");
  if (base.startsWith("http://") || base.startsWith("https://")) {
    return `${base}${props.path}`;
  }
  const prefix = base && base !== "/" ? (base.startsWith("/") ? base : `/${base}`) : "";
  return `${window.location.origin}${prefix}${props.path}`;
});

const bodyJson = computed(() => {
  if (typeof props.body === "string") return props.body;
  return JSON.stringify(props.body ?? {}, null, 2);
});

const compactBody = computed(() => {
  if (typeof props.body === "string") {
    try {
      return JSON.stringify(JSON.parse(props.body || "{}"));
    } catch (_err) {
      return props.body;
    }
  }
  return JSON.stringify(props.body ?? {});
});

const escapeSingleQuote = (str) => String(str).replace(/'/g, "'\\''");

const curlCommand = computed(() => {
  const authLine = authHeader.value
    ? `  -H 'Authorization: ${escapeSingleQuote(authHeader.value)}' \\`
    : `  -u '<username>:<password>' \\`;
  return [
    `curl -X ${props.method.toUpperCase()} '${escapeSingleQuote(fullUrl.value)}' \\`,
    authLine,
    `  -H 'Content-Type: application/json' \\`,
    `  -d '${escapeSingleQuote(compactBody.value)}'`,
  ].join("\n");
});

const copyCurl = async () => {
  const text = curlCommand.value;
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(text);
    } else {
      const ta = document.createElement("textarea");
      ta.value = text;
      ta.style.position = "fixed";
      ta.style.opacity = "0";
      document.body.appendChild(ta);
      ta.select();
      document.execCommand("copy");
      document.body.removeChild(ta);
    }
    ElMessage.success(t("common.copied"));
  } catch (_err) {
    ElMessage.error(t("common.error"));
  }
};
</script>

<style scoped lang="scss">
.api-preview {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.api-preview-bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  padding: 8px 10px;
  border: 1px solid var(--tio-border);
  border-radius: var(--tio-radius);
  background: var(--tio-surface-soft);
}

.api-preview-endpoint {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
  flex: 1;
}

.api-method-badge {
  flex: 0 0 auto;
  padding: 2px 6px;
  border-radius: 4px;
  font-family: var(--tio-mono);
  font-size: 11px;
  font-weight: 700;
  letter-spacing: 0.03em;

  &.is-put {
    background: var(--tio-warning-soft);
    color: var(--tio-warning);
  }

  &.is-post {
    background: var(--tio-success-soft);
    color: var(--tio-success);
  }
}

.api-path {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  color: var(--tio-text-strong);
  font-family: var(--tio-mono);
  font-size: 12px;
}

.api-preview-section {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.api-preview-label {
  color: var(--tio-muted);
  font-size: 12px;
  font-weight: 600;
}

.api-preview-resp-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
}

.api-elapsed {
  color: var(--tio-muted);
  font-family: var(--tio-mono);
  font-size: 12px;
}

.api-preview-box {
  max-height: 240px;
  border: 1px solid var(--tio-border);
  border-radius: var(--tio-radius);
  overflow: auto;

  &.is-resp {
    max-height: 200px;
  }
}

.api-preview-json {
  height: auto;
}

@media (max-width: 640px) {
  .api-preview-bar {
    flex-wrap: wrap;
  }

  .api-path {
    white-space: normal;
    word-break: break-all;
  }
}
</style>
