<template>
  <div class="broker-view">
    <header class="workspace-toolbar">
      <div class="toolbar-copy">
        <div class="title-row">
          <h1>{{ $t('mqttBroker.title') }}</h1>
          <el-tag v-if="current?.uptime != null" size="small" effect="plain" class="uptime-tag">
            <el-icon><Clock /></el-icon>
            {{ uptimeLabel }}
          </el-tag>
        </div>
        <p>{{ $t('mqttBroker.subtitle') }}</p>
      </div>
      <div class="toolbar-actions">
        <el-select v-model="range" size="small" class="range-select">
          <el-option value="3h" :label="$t('nats.range3h')" />
          <el-option value="6h" :label="$t('nats.range6h')" />
          <el-option value="12h" :label="$t('nats.range12h')" />
          <el-option value="24h" :label="$t('nats.range24h')" />
        </el-select>
        <el-select v-model="refreshSeconds" size="small" class="refresh-select">
          <el-option :value="0" :label="$t('broker.refreshOff')" />
          <el-option
            v-for="n in [15, 30, 60]"
            :key="n"
            :value="n"
            :label="$t('broker.seconds', { n })"
          />
        </el-select>
        <span class="sampled-at">{{ metaText }}</span>
        <el-tooltip :content="$t('common.refresh')" placement="top">
          <el-button
            link
            size="small"
            :aria-label="$t('common.refresh')"
            :loading="loadingOverview"
            icon="Refresh"
            @click="refreshAll()"
          />
        </el-tooltip>
      </div>
    </header>

    <section class="overview-grid primary-grid">
      <div class="overview-card">
        <div class="card-label">{{ $t('mqttBroker.online') }}</div>
        <div class="card-value">{{ num(current?.connected) }}</div>
        <div class="card-note">{{ $t('mqttBroker.subscriptions') }} {{ num(current?.subscriptions) }}</div>
      </div>
      <div class="overview-card">
        <div class="card-label">{{ $t('mqttBroker.msgRate') }}</div>
        <div class="card-value">{{ rateText }}</div>
        <div class="card-note">msg/s · {{ $t('mqttBroker.recentAvg') }} · {{ $t('broker.uplink') }} / {{ $t('broker.downlink') }}</div>
      </div>
      <div class="overview-card">
        <div class="card-label">{{ $t('mqttBroker.dropped') }}</div>
        <div class="card-value" :class="{ warn: (current?.dropped ?? 0) > 0 }">{{ num(current?.dropped) }}</div>
        <div class="card-note" :class="{ warn: (current?.dropped ?? 0) > 0 }">{{ dropNote }}</div>
      </div>
      <div class="overview-card">
        <div class="card-label">{{ $t('mqttBroker.inflight') }}</div>
        <div class="card-value">{{ num(current?.inflight) }}</div>
        <div v-if="(current?.inflightDropped ?? 0) > 0" class="card-note warn">
          {{ $t('mqttBroker.inflightDropped') }} {{ num(current?.inflightDropped) }}
        </div>
      </div>
    </section>

    <section class="overview-grid secondary-grid">
      <div class="overview-card">
        <div class="card-label">{{ $t('mqttBroker.cumulativeMessages') }}</div>
        <div class="card-value">{{ num(current?.msgIn) }} / {{ num(current?.msgOut) }}</div>
        <div class="card-note">{{ $t('broker.uplink') }} / {{ $t('broker.downlink') }}</div>
      </div>
      <div class="overview-card">
        <div class="card-label">{{ $t('mqttBroker.cumulativeBytes') }}</div>
        <div class="card-value">{{ fmtBytes(current?.bytesIn) }} / {{ fmtBytes(current?.bytesOut) }}</div>
        <div class="card-note">{{ $t('broker.uplink') }} / {{ $t('broker.downlink') }}</div>
      </div>
      <div class="overview-card">
        <div class="card-label">{{ $t('mqttBroker.retained') }}</div>
        <div class="card-value">{{ num(current?.retained) }}</div>
      </div>
      <div class="overview-card">
        <div class="card-label">{{ $t('mqttBroker.memory') }}</div>
        <div class="card-value">{{ fmtBytes(current?.memory) }}</div>
        <div class="card-note">{{ $t('mqttBroker.threads') }} {{ num(current?.threads) }}</div>
      </div>
    </section>

    <section class="charts">
      <LineChart
        :title="$t('mqttBroker.msgRate')"
        unit="msg"
        :series="[
          { key: 'msgInRate', label: $t('mqttBroker.msgIn'), color: '#409eff' },
          { key: 'msgOutRate', label: $t('mqttBroker.msgOut'), color: '#67c23a' },
        ]"
        :points="series"
      />
      <LineChart
        :title="$t('mqttBroker.byteRate')"
        unit="byte"
        :series="[
          { key: 'bytesInRate', label: $t('mqttBroker.bytesIn'), color: '#409eff' },
          { key: 'bytesOutRate', label: $t('mqttBroker.bytesOut'), color: '#67c23a' },
        ]"
        :points="series"
      />
    </section>

    <section class="table-shell">
      <div class="table-toolbar">
        <h2>{{ $t('mqttBroker.clients') }}</h2>
        <div class="filters">
          <el-input
            v-model="filters.q"
            :placeholder="$t('mqttBroker.searchPlaceholder')"
            clearable
            class="filter-search"
            @keyup.enter="search"
            @clear="search"
          />
          <el-button type="primary" icon="Search" @click="search">
            {{ $t('common.search') }}
          </el-button>
        </div>
      </div>

      <el-table
        v-loading="loadingClients"
        :data="clients.items"
        class="clean-table"
        :scrollbar-always-on="false"
        @row-click="openDetail"
      >
        <el-table-column :label="$t('mqttBroker.thingId')" min-width="220">
          <template #default="{ row }">
            <div class="cell-stack">
              <span>{{ row.thingId || row.clientId || '-' }}</span>
              <span v-if="row.thingId && row.clientId && row.clientId !== row.thingId" class="cell-sub">
                client: {{ row.clientId }}
              </span>
            </div>
          </template>
        </el-table-column>
        <el-table-column :label="$t('mqttBroker.status')" width="90">
          <template #default="{ row }">
            <el-tag size="small" :type="row.connected ? 'success' : 'info'">
              {{ row.connected ? $t('mqttBroker.statusOnline') : $t('mqttBroker.statusOffline') }}
            </el-tag>
          </template>
        </el-table-column>
        <el-table-column :label="$t('mqttBroker.address')" min-width="160">
          <template #default="{ row }">{{ row.remote || '-' }}</template>
        </el-table-column>
        <el-table-column :label="$t('mqttBroker.onlineSince')" min-width="120">
          <template #default="{ row }">{{ relativeTime(row.connectedAt) }}</template>
        </el-table-column>
        <el-table-column prop="subscriptions" :label="$t('mqttBroker.subscriptions')" width="100" align="right" />
        <el-table-column prop="inflight" :label="$t('mqttBroker.inflight')" width="90" align="right" />
        <el-table-column :label="$t('mqttBroker.bytes')" min-width="150" align="right">
          <template #default="{ row }">
            <div class="cell-stack">
              <span>{{ fmtBytes(row.bytesIn) }} / {{ fmtBytes(row.bytesOut) }}</span>
            </div>
          </template>
        </el-table-column>
      </el-table>

      <div class="pager">
        <el-pagination
          v-model:current-page="filters.page"
          v-model:page-size="filters.pageSize"
          :total="clients.total"
          :page-sizes="[10, 20, 50, 100, 200]"
          layout="total, sizes, prev, pager, next"
          background
          @current-change="loadClients"
          @size-change="search"
        />
      </div>
    </section>

    <el-drawer
      v-model="detailOpen"
      :size="isPhone ? '100%' : '560px'"
      :title="$t('mqttBroker.detail')"
    >
      <div v-loading="detailLoading" class="drawer-body">
        <el-alert v-if="detailFailed" type="error" :closable="false" :title="$t('mqttBroker.loadFailed')" />
        <template v-else-if="detail">
          <el-descriptions :column="1" border size="small">
            <el-descriptions-item :label="$t('mqttBroker.thingId')">
              {{ detail.thingId || detail.clientId || '-' }}
              <span v-if="detail.thingId && detail.clientId && detail.clientId !== detail.thingId" class="cell-sub">
                (client: {{ detail.clientId }})
              </span>
            </el-descriptions-item>
            <el-descriptions-item :label="$t('mqttBroker.status')">
              <el-tag size="small" :type="detail.connected ? 'success' : 'info'">
                {{ detail.connected ? $t('mqttBroker.statusOnline') : $t('mqttBroker.statusOffline') }}
              </el-tag>
            </el-descriptions-item>
            <el-descriptions-item :label="$t('mqttBroker.address')">{{ detail.remote || '-' }}</el-descriptions-item>
            <el-descriptions-item :label="$t('mqttBroker.onlineSince')">
              {{ relativeTime(detail.connectedAt) }}
              <span class="cell-sub">({{ fmtFull(detail.connectedAt) }})</span>
            </el-descriptions-item>
            <el-descriptions-item :label="$t('mqttBroker.protocol')">{{ protocolLabel(detail.protocolVersion) }}</el-descriptions-item>
            <el-descriptions-item :label="$t('mqttBroker.clean')">{{ detail.clean ? 'true' : 'false' }}</el-descriptions-item>
            <el-descriptions-item :label="$t('mqttBroker.keepalive')">{{ detail.keepalive ?? '-' }}s</el-descriptions-item>
            <el-descriptions-item :label="$t('mqttBroker.inflight')">{{ detail.inflight ?? 0 }}</el-descriptions-item>
            <el-descriptions-item :label="$t('mqttBroker.bytesIn')">{{ fmtBytes(detail.bytesIn) }}</el-descriptions-item>
            <el-descriptions-item :label="$t('mqttBroker.bytesOut')">{{ fmtBytes(detail.bytesOut) }}</el-descriptions-item>
          </el-descriptions>

          <h4>{{ $t('mqttBroker.filter') }} ({{ detail.subscriptions || 0 }})</h4>
          <el-table :data="detail.subscriptionList || []" size="small" class="sub-table">
            <el-table-column prop="filter" :label="$t('mqttBroker.filter')" min-width="220" />
            <el-table-column prop="qos" :label="$t('mqttBroker.qos')" width="70" align="right" />
            <el-table-column width="150">
              <template #default="{ row }">
                <span v-if="row.shareName?.length" class="cell-sub">shared: {{ row.shareName.join(',') }}</span>
                <span v-else-if="row.noLocal" class="cell-sub">no local</span>
                <span v-else-if="row.retainAsPublished" class="cell-sub">retain as published</span>
              </template>
            </el-table-column>
          </el-table>
          <p v-if="!detail.subscriptions?.length" class="empty-hint">{{ $t('mqttBroker.noSubscriptions') }}</p>

          <div class="drawer-actions">
            <el-button type="danger" :disabled="!detail.connected || !detail.thingId" @click="disconnect(detail)">
              {{ $t('mqttBroker.disconnect') }}
            </el-button>
          </div>
        </template>
      </div>
    </el-drawer>
  </div>
</template>

<script setup>
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from "vue";
import dayjs from "dayjs";
import { useI18n } from "vue-i18n";
import { ElMessage, ElMessageBox } from "element-plus";
import useMediaQuery from "@/reactives/useMediaQuery";
import LineChart from "@/components/monitor/LineChart.vue";
import {
  getMQTTClient,
  getMQTTClients,
  getMQTTOverview,
  kickOutClient,
} from "@/apis";

const { t } = useI18n();
const isPhone = useMediaQuery("(max-width: 640px)");

const overview = ref(null);
const loadingOverview = ref(false);
const range = ref("6h");
const refreshSeconds = ref(30);
const clients = reactive({ items: [], total: 0 });
const loadingClients = ref(false);
const filters = reactive({ q: "", page: 1, pageSize: 10 });
const detailOpen = ref(false);
const detailLoading = ref(false);
const detailFailed = ref(false);
const detail = ref(null);
let clientsReqId = 0;
let detailReqId = 0;
let refreshTimer = null;

const current = computed(() => overview.value?.current || null);
const series = computed(() => overview.value?.series || []);
const lastRate = computed(() => (series.value.length ? series.value[series.value.length - 1] : null));
const fmtRate = (v) =>
  v == null ? "-" : Number(v).toLocaleString(undefined, { maximumFractionDigits: 1 });
const avgRate = (key) => {
  const values = series.value
    .slice(-4)
    .map((p) => p[key])
    .filter((v) => v != null);
  if (!values.length) return null;
  return values.reduce((a, b) => a + b, 0) / values.length;
};
const rateText = computed(
  () => `${fmtRate(avgRate("msgInRate"))} / ${fmtRate(avgRate("msgOutRate"))}`
);
const dropNote = computed(
  () => `${t("mqttBroker.dropRate")} ${fmtRate(avgRate("droppedRate"))} msg/s`
);
const uptimeText = (sec) => {
  if (sec == null) return "-";
  if (sec < 60) return t("mqttBroker.durationSeconds", { n: sec });
  if (sec < 3600) return t("mqttBroker.durationMinutes", { n: Math.floor(sec / 60) });
  if (sec < 86400) return t("mqttBroker.durationHours", { n: Math.floor(sec / 3600) });
  return t("mqttBroker.durationDays", { n: Math.floor(sec / 86400) });
};
const uptimeLabel = computed(() =>
  t("mqttBroker.uptimeLabel", { uptime: uptimeText(current.value?.uptime) })
);
const metaText = computed(() => {
  const at = current.value?.time ? dayjs(current.value.time).format("HH:mm:ss") : "-";
  return t("common.sampledAt", { time: at });
});

const fmtFull = (v) => (v ? dayjs(v).format("YYYY-MM-DD HH:mm:ss") : "-");
const relativeTime = (v) => {
  if (!v) return "-";
  const seconds = Math.max(0, Math.floor((Date.now() - dayjs(v).valueOf()) / 1000));
  if (seconds < 60) return t("broker.justNow");
  if (seconds < 3600) return t("broker.minutesAgo", { n: Math.floor(seconds / 60) });
  if (seconds < 86400) return t("broker.hoursAgo", { n: Math.floor(seconds / 3600) });
  return t("broker.daysAgo", { n: Math.floor(seconds / 86400) });
};
const num = (v) => Number(v ?? 0).toLocaleString();
const protocolLabel = (v) => {
  switch (v) {
    case 3:
      return "MQTT 3.1";
    case 4:
      return "MQTT 3.1.1";
    case 5:
      return "MQTT 5.0";
    default:
      return v ? `MQTT (${v})` : "-";
  }
};
const fmtBytes = (v) => {
  const n = Number(v ?? 0);
  if (n >= 1024 * 1024) return `${(n / 1024 / 1024).toFixed(1)} MB`;
  if (n >= 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${n} B`;
};

const loadOverview = async (silent = false) => {
  if (!silent) loadingOverview.value = true;
  try {
    overview.value = (await getMQTTOverview(range.value)).data;
  } catch (error) {
    // The request interceptor reports the failure; keep the previous data.
  } finally {
    if (!silent) loadingOverview.value = false;
  }
};

const loadClients = async (silent = false) => {
  const reqId = ++clientsReqId;
  if (!silent) loadingClients.value = true;
  try {
    const res = await getMQTTClients({
      q: filters.q || undefined,
      page: filters.page,
      pageSize: filters.pageSize,
    });
    if (reqId !== clientsReqId) return;
    clients.items = res.data.items || [];
    clients.total = res.data.total || 0;
  } catch (error) {
    // Keep the previous page; the interceptor reports the failure.
  } finally {
    if (reqId === clientsReqId && !silent) loadingClients.value = false;
  }
};

const search = () => {
  filters.page = 1;
  loadClients();
};

const openDetail = async (row) => {
  const reqId = ++detailReqId;
  detailOpen.value = true;
  detailLoading.value = true;
  detailFailed.value = false;
  detail.value = null;
  try {
    const res = await getMQTTClient(row.clientId);
    if (reqId !== detailReqId) return;
    detail.value = res.data;
  } catch (error) {
    if (reqId === detailReqId) detailFailed.value = true;
  } finally {
    if (reqId === detailReqId) detailLoading.value = false;
  }
};

const disconnect = async (row) => {
  if (!row?.thingId) return;
  try {
    await ElMessageBox.confirm(t("mqttBroker.disconnectConfirm"), t("mqttBroker.disconnect"), {
      type: "warning",
    });
  } catch (error) {
    return;
  }
  try {
    await kickOutClient(row.thingId);
    ElMessage.success(t("mqttBroker.disconnectDone"));
    detailOpen.value = false;
    loadClients(true);
  } catch (error) {
    // The interceptor reports the failure.
  }
};

const refreshAll = (silent = false) => {
  loadOverview(silent);
  loadClients(silent);
};
const stopAutoRefresh = () => {
  if (refreshTimer) clearInterval(refreshTimer);
  refreshTimer = null;
};
const startAutoRefresh = () => {
  stopAutoRefresh();
  if (!refreshSeconds.value) return;
  refreshTimer = setInterval(() => {
    if (document.hidden || loadingOverview.value || loadingClients.value) return;
    refreshAll(true);
  }, refreshSeconds.value * 1000);
};

watch(refreshSeconds, startAutoRefresh);
watch(range, () => loadOverview());
onMounted(() => {
  refreshAll();
  startAutoRefresh();
});
onBeforeUnmount(stopAutoRefresh);
</script>

<style scoped lang="scss">
.broker-view {
  padding: 20px 24px 32px;
  overflow: auto;
}

.workspace-toolbar {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 16px;
  margin-bottom: 18px;

  .toolbar-actions {
    display: flex;
    align-items: center;
    gap: 8px;
  }

  h1 {
    margin: 0 0 4px;
    font-size: 24px;
  }

  p {
    margin: 0;
    color: var(--el-text-color-secondary);
    font-size: 13px;
  }
}

.range-select {
  width: 128px;
}

.title-row {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}

.title-row h1 {
  margin: 0;
}

.uptime-tag {
  font-weight: 500;
}

.sampled-at {
  color: var(--el-text-color-secondary);
  font-size: 12px;
  white-space: nowrap;
}

.primary-grid {
  margin-bottom: 10px;
}

.primary-grid .card-value {
  font-size: 24px;
}

.secondary-grid .overview-card {
  background: var(--el-fill-color-lighter);
  border-color: transparent;
}

.secondary-grid .card-value {
  font-size: 16px;
  font-weight: 500;
}

.card-value.warn,
.card-note.warn {
  color: var(--el-color-danger);
}

.refresh-select {
  width: 100px;
}

.overview-grid {
  display: grid;
  grid-template-columns: repeat(4, minmax(0, 1fr));
  gap: 12px;
  margin-bottom: 16px;
}

.overview-card {
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 8px;
  background: var(--el-bg-color);
  padding: 12px 14px;
}

.card-label {
  color: var(--el-text-color-secondary);
  font-size: 12px;
}

.card-value {
  margin-top: 6px;
  font-size: 20px;
  font-weight: 600;
}

.card-note {
  margin-top: 4px;
  color: var(--el-text-color-secondary);
  font-size: 11px;
}

.charts {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 12px;
  margin-bottom: 18px;
}

.table-shell {
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 8px;
  background: var(--el-bg-color);
  padding: 16px;
}

.table-toolbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  margin-bottom: 12px;

  h2 {
    margin: 0;
    font-size: 16px;
  }
}

.filters {
  display: flex;
  align-items: center;
  gap: 8px;
}

.filter-search {
  width: 240px;
}

.pager {
  display: flex;
  justify-content: flex-end;
  margin-top: 12px;
}

.cell-stack {
  display: flex;
  flex-direction: column;
}

.cell-sub {
  color: var(--el-text-color-secondary);
  font-size: 11px;
}

.empty-hint {
  color: var(--el-text-color-secondary);
  font-size: 12px;
}

.sub-table {
  margin-top: 8px;
}

.drawer-body {
  padding-bottom: 24px;
}

.drawer-actions {
  margin-top: 16px;
}

@media (max-width: 1100px) {
  .overview-grid {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }

  .charts {
    grid-template-columns: 1fr;
  }
}

@media (max-width: 640px) {
  .workspace-toolbar {
    flex-direction: column;
  }

  .toolbar-actions {
    flex-wrap: wrap;
  }

  .filters {
    flex-direction: column;
    align-items: stretch;
  }

  .filter-search {
    width: 100%;
  }
}
</style>
