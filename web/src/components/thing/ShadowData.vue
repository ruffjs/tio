<template>
  <section class="shadow-state-card">
    <div class="shadow-state-card-header">
      <div class="shadow-state-card-head-left">
        <span>{{ $t('things.shadowData') }}</span>
        <div class="shadow-view-switch" role="tablist">
          <button
            type="button"
            role="tab"
            :aria-selected="viewMode === 'properties'"
            :class="{ 'is-active': viewMode === 'properties' }"
            @click="viewMode = 'properties'"
          >
            {{ $t('things.viewProperties') }}
          </button>
          <button
            type="button"
            role="tab"
            :aria-selected="viewMode === 'json'"
            :class="{ 'is-active': viewMode === 'json' }"
            @click="viewMode = 'json'"
          >
            {{ $t('things.viewJson') }}
          </button>
        </div>
      </div>
      <div class="shadow-state-card-buttons">
        <el-switch
          v-if="viewMode === 'json'"
          v-model="isJSONViewTreeMode"
          size="small"
          inline-prompt
          :active-text="$t('common.tree')"
          :inactive-text="$t('common.text')"
        />
        <button
          v-if="viewMode === 'properties' && deltaCount > 0"
          type="button"
          class="shadow-delta-toggle"
          :class="{ 'is-active': onlyDelta }"
          :aria-pressed="onlyDelta"
          :title="$t('things.onlyDelta', { n: deltaCount })"
          @click="onlyDelta = !onlyDelta"
        >
          <span class="shadow-delta-dot" aria-hidden="true"></span>
          <span>{{ $t('things.pendingSyncCount', { n: deltaCount }) }}</span>
        </button>
        <el-button size="small" @click="emit('call', null)">{{ $t('things.setDesired') }}</el-button>
        <el-button v-if="!isMobile" size="small" @click="handleSetReported">{{ $t('things.setReported') }}</el-button>
      </div>
    </div>

    <div v-if="viewMode === 'properties'" class="shadow-prop-container">
      <div v-if="propertyRows.length > 8" class="shadow-prop-toolbar">
        <el-input
          v-model="propFilter"
          size="small"
          clearable
          class="prop-filter-input"
          :placeholder="$t('things.filterProperties')"
        />
      </div>

      <div v-if="filteredRows.length === 0" class="shadow-prop-empty">
        <p>{{ $t('things.noShadowProperties') }}</p>
        <el-button
          v-if="propertyRows.length === 0"
          link
          type="primary"
          size="small"
          @click="emit('call', null)"
        >
          {{ $t('things.setDesired') }}
        </el-button>
        <el-button
          v-else
          link
          type="primary"
          size="small"
          @click="onlyDelta = false; propFilter = ''"
        >
          {{ $t('common.reset') }}
        </el-button>
      </div>

      <div v-else class="shadow-prop-list">
        <div class="shadow-prop-header">
          <span>{{ $t('things.propertyName') }}</span>
          <span>{{ $t('things.reported') }}</span>
          <span>{{ $t('things.desired') }}</span>
          <span></span>
        </div>
        <div
          v-for="row in filteredRows"
          :key="row.key"
          class="shadow-prop-entry"
          :class="{ 'is-delta': row.hasDelta }"
        >
          <div class="shadow-prop-row">
            <div class="prop-key-cell">
              <div class="prop-key-line">
                <code class="prop-key">{{ row.key }}</code>
                <span v-if="row.hasDelta" class="prop-delta-pill">
                  {{ $t('things.pendingSync') }}
                </span>
              </div>
              <span
                v-if="row.updatedAt > 0"
                class="prop-time"
                :title="formatFullTime(row.updatedAt)"
              >
                {{ formatRelativeTime(row.updatedAt) }}
              </span>
            </div>

            <div class="prop-val-cell prop-reported">
              <span class="prop-mobile-label">{{ $t('things.reported') }}</span>
              <span v-if="!row.hasReported" class="prop-empty-val">—</span>
              <span
                v-else-if="typeof row.reportedVal === 'boolean'"
                :class="['prop-bool-pill', row.reportedVal ? 'is-true' : '']"
              >
                {{ String(row.reportedVal) }}
              </span>
              <button
                v-else-if="isComplex(row.reportedVal)"
                type="button"
                class="prop-complex-btn"
                @click="toggleExpand(row.key)"
              >
                <el-icon>
                  <ArrowDown v-if="expandedKeys.has(row.key)" />
                  <ArrowRight v-else />
                </el-icon>
                <span>{{ formatComplexSummary(row.reportedVal) }}</span>
              </button>
              <code v-else class="prop-primitive">{{ formatPrimitive(row.reportedVal) }}</code>
            </div>

            <div
              class="prop-val-cell prop-desired"
              :class="{ 'is-absent-mobile': !row.hasDesired }"
            >
              <span class="prop-mobile-label">{{ $t('things.desired') }}</span>
              <span v-if="!row.hasDesired" class="prop-empty-val">—</span>
              <span
                v-else-if="typeof row.desiredVal === 'boolean'"
                :class="['prop-bool-pill', row.desiredVal ? 'is-true' : '']"
              >
                {{ String(row.desiredVal) }}
              </span>
              <button
                v-else-if="isComplex(row.desiredVal)"
                type="button"
                class="prop-complex-btn"
                @click="toggleExpand(row.key)"
              >
                <el-icon>
                  <ArrowDown v-if="expandedKeys.has(row.key)" />
                  <ArrowRight v-else />
                </el-icon>
                <span>{{ formatComplexSummary(row.desiredVal) }}</span>
              </button>
              <code
                v-else
                class="prop-primitive"
                :class="{ 'is-delta-val': row.hasDelta }"
              >
                {{ formatPrimitive(row.desiredVal) }}
              </code>
            </div>

            <div class="prop-action-cell">
              <el-button
                icon="EditPen"
                link
                size="small"
                :title="$t('things.editDesiredProp')"
                :aria-label="$t('things.editDesiredProp')"
                @click="emitEdit(row)"
              />
            </div>
          </div>

          <div
            v-if="expandedKeys.has(row.key) && (isComplex(row.reportedVal) || isComplex(row.desiredVal))"
            class="prop-expanded"
          >
            <div v-if="row.hasReported && isComplex(row.reportedVal)" class="prop-expanded-block">
              <span class="prop-expanded-label">{{ $t('things.reported') }}</span>
              <pre>{{ formatJson(row.reportedVal) }}</pre>
            </div>
            <div v-if="row.hasDesired && isComplex(row.desiredVal)" class="prop-expanded-block">
              <span class="prop-expanded-label">{{ $t('things.desired') }}</span>
              <pre>{{ formatJson(row.desiredVal) }}</pre>
            </div>
          </div>
        </div>
      </div>
    </div>

    <div v-else class="shadow-state-card-main">
      <JSONEditor
        :mode="isJSONViewTreeMode ? 'tree' : 'text'"
        :model-value="JSON.stringify(currentShadow)"
        read-only
        class="shadow-state-card-code"
      />
    </div>
  </section>

  <MqttPublish
    v-if="!isMobile"
    :visible="isMqttPublishShown"
    :conn-config="mqttPublishConnConf"
    :type="mqttPublishTitle"
    :topic="mqttPublishTopic"
    :payload="mqttPublishPayload"
    :paytype="mqttPublishPaytype"
    @close="handleCloseMqttPublish"
    @done="handleDoneMqttPublish"
  />
</template>

<script setup>
import { computed, h, onBeforeUnmount, onMounted, ref, shallowRef, watch } from "vue";
import { useStore } from "vuex";
import dayjs from "dayjs";
import isEqual from "lodash/isEqual";
import { ElMessageBox } from "element-plus";
import { useI18n } from "vue-i18n";
import { genClientToken, genConnectedCallbackToken } from "@/utils/generators";
import { resolveThingEncoding, resolveThingProtocol } from "@/utils/protocol";
import MqttPublish from "@/components/thing/MqttPublishForThingView.vue";
import JSONEditor from "../common/JSONEditor.vue";
import useThingsAndShadows from "@/reactives/useThingsAndShadows";
import useLayout from "@/reactives/useLayout";
import useMediaQuery from "@/reactives/useMediaQuery";
import useMqtt from "@/reactives/useMqtt";
import { TSCE_MQTT } from "@/utils/event";
import useThingEvent from "@/reactives/useThingEvent";

const emit = defineEmits(["call"]);
const store = useStore();
const { t } = useI18n();
const isMobile = useMediaQuery("(max-width: 900px)");
const ccbt = shallowRef("");
const { currentShadow } = useThingsAndShadows();
const {
  delegateSharedStates,
  getConnConfigsByClientId,
  selectConnection,
  connect,
} = useMqtt();
const { showMqttConnForm } = useLayout();
const { onSomethingStatusChange } = useThingEvent();

const viewMode = ref("properties");
const isJSONViewTreeMode = ref(false);
const onlyDelta = ref(false);
const propFilter = ref("");
const expandedKeys = ref(new Set());
const nowTick = ref(Date.now());
let tickTimer = null;

onMounted(() => {
  tickTimer = setInterval(() => {
    nowTick.value = Date.now();
  }, 30 * 1000);
});
onBeforeUnmount(() => {
  if (tickTimer) clearInterval(tickTimer);
  tickTimer = null;
});

const isPlainObject = (v) => v !== null && typeof v === "object" && !Array.isArray(v);
const isComplex = (v) => v !== null && typeof v === "object";

const hasDesiredDelta = (reportedVal, desiredVal) => {
  if (desiredVal === undefined) return false;
  if (isPlainObject(reportedVal) && isPlainObject(desiredVal)) {
    return Object.keys(desiredVal).some((k) =>
      hasDesiredDelta(reportedVal[k], desiredVal[k])
    );
  }
  if (isComplex(reportedVal) || isComplex(desiredVal)) {
    return !isEqual(reportedVal, desiredVal);
  }
  return reportedVal !== desiredVal;
};

const extractLatestTs = (metaNode) => {
  if (!metaNode || typeof metaNode !== "object") return 0;
  if (typeof metaNode.timestamp === "number") return metaNode.timestamp;
  let max = 0;
  for (const val of Object.values(metaNode)) {
    const ts = extractLatestTs(val);
    if (ts > max) max = ts;
  }
  return max;
};

const formatRelativeTime = (ts) => {
  if (!ts) return "";
  const seconds = Math.max(0, Math.floor((nowTick.value - ts) / 1000));
  if (seconds < 60) return t("broker.justNow");
  if (seconds < 3600) return t("broker.minutesAgo", { n: Math.floor(seconds / 60) });
  if (seconds < 86400) return t("broker.hoursAgo", { n: Math.floor(seconds / 3600) });
  return t("broker.daysAgo", { n: Math.floor(seconds / 86400) });
};

const formatFullTime = (ts) => (ts ? dayjs(ts).format("YYYY-MM-DD HH:mm:ss") : "");
const formatPrimitive = (v) => (v === null ? "null" : String(v));
const formatJson = (v) => JSON.stringify(v, null, 2);
const formatComplexSummary = (v) =>
  Array.isArray(v)
    ? t("things.arraySummary", { n: v.length })
    : t("things.objectSummary", { n: Object.keys(v).length });

const toggleExpand = (key) => {
  const next = new Set(expandedKeys.value);
  if (next.has(key)) next.delete(key);
  else next.add(key);
  expandedKeys.value = next;
};

const emitEdit = (row) => {
  const value = row.hasDesired ? row.desiredVal : row.reportedVal;
  emit("call", { [row.key]: value });
};

const propertyRows = computed(() => {
  const reported = currentShadow.value?.state?.reported || {};
  const desired = currentShadow.value?.state?.desired || {};
  const metaReported = currentShadow.value?.metadata?.reported || {};
  const metaDesired = currentShadow.value?.metadata?.desired || {};
  const keys = new Set([...Object.keys(reported), ...Object.keys(desired)]);

  const rows = [];
  for (const key of keys) {
    const hasReported = Object.prototype.hasOwnProperty.call(reported, key);
    const hasDesired = Object.prototype.hasOwnProperty.call(desired, key);
    const reportedVal = hasReported ? reported[key] : undefined;
    const desiredVal = hasDesired ? desired[key] : undefined;
    const updatedAt = Math.max(
      extractLatestTs(metaReported[key]),
      extractLatestTs(metaDesired[key])
    );
    rows.push({
      key,
      hasReported,
      hasDesired,
      reportedVal,
      desiredVal,
      hasDelta: hasDesired ? hasDesiredDelta(reportedVal, desiredVal) : false,
      updatedAt,
    });
  }
  rows.sort((a, b) => {
    if (a.hasDelta !== b.hasDelta) return a.hasDelta ? -1 : 1;
    return a.key.localeCompare(b.key);
  });
  return rows;
});

const deltaCount = computed(
  () => propertyRows.value.filter((row) => row.hasDelta).length
);

watch(deltaCount, (n) => {
  if (n === 0) onlyDelta.value = false;
});
watch(
  () => currentShadow.value?.thingId,
  () => {
    onlyDelta.value = false;
    propFilter.value = "";
    expandedKeys.value = new Set();
  }
);

const filteredRows = computed(() => {
  const kw = propFilter.value.trim().toLowerCase();
  return propertyRows.value.filter((row) => {
    if (onlyDelta.value && !row.hasDelta) return false;
    if (kw && !row.key.toLowerCase().includes(kw)) return false;
    return true;
  });
});

// Desktop MQTT Set Reported support
const isMqttPublishShown = ref(false);
const mqttPublishConnConf = ref(null);
const mqttPublishTitle = ref("");
const mqttPublishTopic = ref("");
const mqttPublishPayload = ref("");
const mqttPublishPaytype = ref("");

const handleCloseMqttPublish = () => {
  isMqttPublishShown.value = false;
  mqttPublishConnConf.value = null;
  mqttPublishTitle.value = "";
  mqttPublishTopic.value = "";
  mqttPublishPayload.value = "";
  mqttPublishPaytype.value = "";
};
const handleDoneMqttPublish = (err) => {
  if (!err) handleCloseMqttPublish();
};
const showSetReportedForm = (config) => {
  const thingId = currentShadow.value.thingId;
  const protocol = resolveThingProtocol(
    thingId,
    store.state.app.things,
    store.state.app.tioConfig
  );
  ccbt.value = "";
  selectConnection(config);
  mqttPublishConnConf.value = config;
  mqttPublishTitle.value = "Set Reported";
  if (protocol === "simple") {
    mqttPublishTopic.value = `tio/${thingId}/up/shadow_update`;
    mqttPublishPayload.value = JSON.stringify({ state: {} }, null, 2);
  } else {
    mqttPublishTopic.value = `$iothub/things/${thingId}/shadows/name/default/update`;
    mqttPublishPayload.value = JSON.stringify(
      {
        state: {
          reported: {},
        },
        clientToken: genClientToken(),
        version: 0,
      },
      null,
      2
    );
  }
  const encoding = resolveThingEncoding(
    thingId,
    store.state.app.things,
    store.state.app.tioConfig
  );
  mqttPublishPaytype.value = encoding === "cbor" ? "CBOR" : "JSON";
  isMqttPublishShown.value = true;
};

const confirmForCreateMqttClient = () => {
  ElMessageBox.confirm(
    h("div", [
      h("p", t("mqtt.createClientConfirm")),
      h("p", t("mqtt.subscribeSuggestedAfterConnect")),
    ]),
    t("common.confirm"),
    {
      confirmButtonText: t("mqtt.create"),
      cancelButtonText: t("common.cancel"),
    }
  )
    .then(() => {
      ccbt.value = showMqttConnForm(null, currentShadow.value.thingId);
    })
    .catch(() => {});
};
const confirmForConnectMqttClient = (config) => {
  ElMessageBox.confirm(
    h("div", [
      h("p", t("mqtt.connectClientConfirm")),
      h("p", t("mqtt.subscribeSuggestedAfterConnect")),
    ]),
    t("common.confirm"),
    {
      confirmButtonText: t("mqtt.connect"),
      cancelButtonText: t("common.cancel"),
    }
  )
    .then(() => {
      ccbt.value = genConnectedCallbackToken();
      selectConnection(config);
      connect(config, ccbt.value);
    })
    .catch(() => {});
};
const handleSetReported = () => {
  const conns = getConnConfigsByClientId(currentShadow.value.thingId);
  if (conns.length > 0) {
    const activedConnConf = conns.find(
      (config) => delegateSharedStates.value[config.id]?.client?.connected
    );
    if (activedConnConf) {
      showSetReportedForm(activedConnConf);
    } else {
      confirmForConnectMqttClient(conns[0]);
    }
  } else {
    confirmForCreateMqttClient();
  }
};
onSomethingStatusChange(({ thingId, type, about }) => {
  if (
    thingId === currentShadow.value.thingId &&
    about.connectedToken &&
    about.connectedToken === ccbt.value &&
    type === TSCE_MQTT
  ) {
    showSetReportedForm(about.connConfig);
  }
});
</script>

<style scoped lang="scss">
.shadow-state-card {
  display: flex;
  flex-direction: column;
  width: 100%;
  height: 100%;
  min-height: 0;
  border: 1px solid var(--tio-border);
  border-radius: var(--tio-radius-lg);
  background: var(--tio-surface);
  overflow: hidden;

  .shadow-state-card-header {
    display: flex;
    justify-content: space-between;
    align-items: center;
    gap: 12px;
    padding: 12px 16px;
    border-bottom: 1px solid var(--tio-border);

    .shadow-state-card-head-left {
      display: flex;
      align-items: center;
      flex-wrap: wrap;
      gap: 10px;
      min-width: 0;

      > span {
        color: var(--tio-text-strong);
        font-size: 13px;
        font-weight: 750;
        letter-spacing: 0.02em;
        white-space: nowrap;
      }
    }

    .shadow-view-switch {
      display: inline-flex;
      padding: 2px;
      border: 1px solid var(--tio-border);
      border-radius: var(--tio-radius);
      background: var(--tio-surface-soft);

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

    .shadow-delta-toggle {
      display: inline-flex;
      align-items: center;
      gap: 5px;
      height: 24px;
      padding: 0 9px;
      border: 1px solid rgba(217, 119, 6, 0.35);
      border-radius: 999px;
      background: var(--tio-warning-soft);
      color: var(--tio-warning);
      font-size: 12px;
      font-weight: 600;
      white-space: nowrap;
      cursor: pointer;
      transition: background-color 0.15s ease, border-color 0.15s ease, color 0.15s ease;

      .shadow-delta-dot {
        width: 6px;
        height: 6px;
        border-radius: 50%;
        background: currentColor;
      }

      &.is-active {
        border-color: var(--tio-warning);
        background: var(--tio-warning);
        color: #ffffff;
      }
    }

    .shadow-state-card-buttons {
      display: flex;
      align-items: center;
      justify-content: flex-end;
      flex-wrap: wrap;
      gap: 6px;

      .el-button + .el-button {
        margin-left: 0;
      }
    }

    :deep(.el-switch) {
      --el-switch-off-color: var(--tio-muted);
    }
  }

  .shadow-prop-container {
    display: flex;
    flex-direction: column;
    flex: 1;
    min-height: 0;
    overflow-y: auto;
  }

  .shadow-prop-toolbar {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 8px;
    padding: 8px 16px;
    border-bottom: 1px solid var(--tio-border);

    .prop-filter-input {
      width: 200px;
    }
  }

  .shadow-prop-empty {
    display: flex;
    flex-direction: column;
    align-items: center;
    justify-content: center;
    gap: 4px;
    padding: 36px 16px;
    color: var(--tio-muted);
    font-size: 13px;

    p {
      margin: 0;
    }
  }

  .shadow-prop-list {
    display: flex;
    flex-direction: column;
  }

  .shadow-prop-header {
    display: grid;
    grid-template-columns: minmax(140px, 1.1fr) minmax(0, 1.2fr) minmax(0, 1.2fr) 36px;
    gap: 12px;
    padding: 8px 16px;
    border-bottom: 1px solid var(--tio-border);
    background: var(--tio-surface-soft);
    color: var(--tio-muted);
    font-size: 11px;
    font-weight: 700;
  }

  .shadow-prop-entry {
    border-bottom: 1px solid var(--tio-border);

    &:last-child {
      border-bottom: 0;
    }

    &.is-delta {
      background: var(--tio-warning-soft);
      box-shadow: inset 3px 0 0 var(--tio-warning);
    }
  }

  .shadow-prop-row {
    display: grid;
    grid-template-columns: minmax(140px, 1.1fr) minmax(0, 1.2fr) minmax(0, 1.2fr) 36px;
    align-items: center;
    gap: 12px;
    padding: 11px 16px;
    transition: background-color 0.14s ease;

    &:hover {
      background: var(--tio-surface-soft);
    }
  }

  .prop-key-cell {
    display: flex;
    flex-direction: column;
    gap: 2px;
    min-width: 0;
  }

  .prop-key-line {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 6px;
    min-width: 0;
  }

  .prop-key {
    color: var(--tio-text-strong);
    font-family: var(--tio-mono);
    font-size: 13px;
    font-weight: 600;
    word-break: break-all;
  }

  .prop-delta-pill {
    padding: 1px 6px;
    border-radius: 999px;
    background: var(--tio-warning-soft);
    border: 1px solid rgba(217, 119, 6, 0.35);
    color: var(--tio-warning);
    font-size: 10px;
    font-weight: 700;
    white-space: nowrap;
  }

  .prop-time {
    color: var(--tio-muted);
    font-size: 11px;
    cursor: default;
  }

  .prop-val-cell {
    min-width: 0;
    word-break: break-word;
  }

  .prop-mobile-label {
    display: none;
  }

  .prop-empty-val {
    color: var(--tio-muted);
    font-size: 12px;
  }

  .prop-primitive {
    color: var(--tio-text);
    font-family: var(--tio-mono);
    font-size: 13px;
    word-break: break-all;

    &.is-delta-val {
      color: var(--tio-warning);
      font-weight: 650;
    }
  }

  .prop-bool-pill {
    display: inline-flex;
    align-items: center;
    padding: 1px 8px;
    border-radius: 999px;
    background: var(--tio-surface-soft);
    border: 1px solid var(--tio-border);
    color: var(--tio-muted);
    font-family: var(--tio-mono);
    font-size: 12px;
    font-weight: 600;

    &.is-true {
      border-color: rgba(34, 197, 94, 0.3);
      background: var(--tio-success-soft);
      color: var(--tio-success);
    }
  }

  .prop-complex-btn {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    padding: 2px 8px;
    border: 1px solid var(--tio-border);
    border-radius: 4px;
    background: var(--tio-surface-soft);
    color: var(--tio-link);
    font-family: var(--tio-mono);
    font-size: 12px;
    cursor: pointer;

    &:hover {
      border-color: var(--tio-accent);
    }
  }

  .prop-action-cell {
    display: flex;
    justify-content: flex-end;
  }

  .prop-expanded {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(220px, 1fr));
    gap: 10px;
    padding: 0 16px 12px;
  }

  .prop-expanded-block {
    border: 1px solid var(--tio-border);
    border-radius: var(--tio-radius);
    background: var(--tio-surface);
    overflow: hidden;

    .prop-expanded-label {
      display: block;
      padding: 4px 10px;
      border-bottom: 1px solid var(--tio-border);
      background: var(--tio-surface-soft);
      color: var(--tio-muted);
      font-size: 11px;
      font-weight: 650;
    }

    pre {
      margin: 0;
      padding: 8px 10px;
      max-height: 220px;
      overflow: auto;
      color: var(--tio-text);
      font-family: var(--tio-mono);
      font-size: 12px;
      line-height: 1.45;
      white-space: pre-wrap;
      word-break: break-all;
    }
  }

  .shadow-state-card-main {
    flex: 1;
    min-height: 0;
    overflow: hidden;

    .shadow-state-card-code {
      position: relative;
      width: 100%;
      height: 100%;
      overflow: hidden;
    }
  }
}

@media (max-width: 1100px) {
  .shadow-state-card {
    .shadow-state-card-main {
      height: 55dvh;
      min-height: 360px;

      .shadow-state-card-code {
        height: 100%;
        min-height: 360px;
      }
    }
  }
}

@media (max-width: 640px) {
  .shadow-state-card {
    .shadow-state-card-header {
      flex-direction: column;
      align-items: stretch;
      gap: 8px;
      padding: 12px 14px;

      .shadow-state-card-head-left {
        justify-content: space-between;
      }

      .shadow-state-card-buttons {
        justify-content: flex-end;
        gap: 8px;

        .shadow-delta-toggle {
          margin-right: auto;
        }
      }
    }

    .shadow-prop-toolbar {
      padding: 8px 14px;

      .prop-filter-input {
        flex: 1;
        width: auto;
        min-width: 140px;
      }
    }

    .shadow-prop-header {
      display: none;
    }

    .shadow-prop-row {
      grid-template-columns: minmax(0, 1fr) auto;
      align-items: start;
      gap: 6px 10px;
      padding: 12px 14px;

      &:hover {
        background: transparent;
      }
    }

    .prop-key-cell {
      grid-column: 1;
      grid-row: 1;
    }

    .prop-action-cell {
      grid-column: 2;
      grid-row: 1;
      align-self: start;
      margin-top: -2px;
    }

    .prop-val-cell {
      grid-column: 1 / -1;
      display: flex;
      align-items: flex-start;
      gap: 8px;

      &.is-absent-mobile {
        display: none;
      }
    }

    .prop-mobile-label {
      display: inline-block;
      flex: 0 0 48px;
      color: var(--tio-muted);
      font-size: 12px;
      line-height: 22px;
    }

    .prop-expanded {
      padding: 0 14px 12px;
    }
  }
}
</style>

<style lang="scss">
.shadow-state-card {
  .shadow-state-card-main {
    .shadow-state-card-code {
      .jse-main {
        position: relative;
        height: 100%;
        border-radius: 0;

        .jse-tree-mode,
        .jse-text-mode {
          border: none;
          border-radius: 0;

          .jse-contents {
            border: none;
            border-radius: 0;
          }
        }
      }

      @media (max-width: 640px) {
        .jse-text-mode {
          .cm-gutters {
            display: none !important;
          }

          .cm-editor {
            font-size: 12px;
          }

          .cm-content {
            padding: 6px 8px;
          }
        }
      }
    }
  }
}
</style>
