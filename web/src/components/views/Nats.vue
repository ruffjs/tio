<template>
  <div class="broker-view">
    <header class="workspace-toolbar">
      <div class="toolbar-copy">
        <h1>{{ $t('nats.title') }}</h1>
        <p>{{ $t('nats.subtitle') }}</p>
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
        <span class="sampled-at">{{ sampledAtText }}</span>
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

    <section class="section-card">
      <header class="section-head">
        <h2>{{ $t('nats.forward') }}</h2>
        <p class="section-note">{{ $t('nats.forwardNote') }}</p>
      </header>
    <section class="overview-grid">
      <div class="overview-card">
        <div class="card-label">{{ $t('nats.reliable') }}</div>
        <div class="card-value">
          <el-tag size="small" :type="jetStream ? 'success' : 'info'">
            {{ jetStream ? $t('nats.on') : $t('nats.off') }}
          </el-tag>
        </div>
        <div class="card-note">{{ jetStream ? $t('nats.reliableHintOn') : $t('nats.reliableHintOff') }}</div>
      </div>
      <div class="overview-card">
        <div class="card-label">{{ $t('nats.queue') }}</div>
        <div class="card-value">{{ num(bridge?.queueMessages) }} <small>/ {{ num(bridge?.queueMaxMessages) }}</small></div>
        <div class="card-note">{{ $t('nats.inflight') }} {{ num(bridge?.inflight) }} · {{ fmtBytes(bridge?.queueBytes) }} / {{ fmtBytes(bridge?.queueMaxBytes) }}</div>
      </div>
      <div class="overview-card">
        <div class="card-label">{{ $t('nats.sent') }}</div>
        <div class="card-value">{{ num(bridge?.sent) }}</div>
        <div class="card-note">{{ $t('nats.retried') }} {{ num(bridge?.retried) }}</div>
      </div>
      <div class="overview-card">
        <div class="card-label">{{ $t('nats.dropped') }}</div>
        <div class="card-value">{{ num(bridge?.dropped) }}</div>
        <div class="card-note">{{ dropReasonText }}</div>
      </div>
    </section>

    <section class="charts">
      <LineChart
        :title="$t('nats.forwardRate')"
        unit="msg"
        :series="[
          { key: 'sentRate', label: $t('nats.sent'), color: '#409eff' },
          { key: 'droppedRate', label: $t('nats.dropped'), color: '#f56c6c' },
        ]"
        :points="bridgeSeries"
      />
      <LineChart
        :title="$t('nats.queueDepth')"
        unit="count"
        :series="[{ key: 'queueMessages', label: $t('nats.queue'), color: '#e6a23c' }]"
        :points="bridgeSeries"
      />
    </section>
    </section>

    <section class="section-card">
      <header class="section-head">
        <h2>{{ $t('nats.server') }}</h2>
        <p class="section-note">{{ $t('nats.serverNote') }}</p>
      </header>
    <el-alert
      v-if="nats && !serverAvailable"
      type="info"
      :closable="false"
      :title="$t('nats.serverUnavailable')"
      class="server-alert"
    />
    <template v-else-if="nats">
      <section class="overview-grid server-grid">
        <div class="overview-card">
          <div class="card-label">{{ $t('nats.mode') }}</div>
          <div class="card-value">{{ modeLabel }}</div>
          <div class="card-note">NATS</div>
        </div>
        <div class="overview-card">
          <div class="card-label">{{ $t('broker.node') }}</div>
          <div class="card-value">{{ server?.node || '-' }}</div>
          <div class="card-note">NATS {{ server?.version || '-' }}</div>
        </div>
        <div class="overview-card">
          <div class="card-label">{{ $t('broker.onlineConnections') }}</div>
          <div class="card-value">{{ num(server?.connections) }}</div>
          <div class="card-note">{{ $t('nats.internalConnections') }}</div>
        </div>
      </section>
      <section class="charts">
        <LineChart
          :title="$t('broker.msgRate')"
          unit="msg"
          :series="[{ key: 'msgRate', label: $t('broker.msgRate'), color: '#409eff' }]"
          :points="serverSeries"
        />
        <LineChart
          :title="$t('broker.byteRate')"
          unit="byte"
          :series="[{ key: 'byteRate', label: $t('broker.byteRate'), color: '#67c23a' }]"
          :points="serverSeries"
        />
      </section>
    </template>

    <section v-if="serverAvailable" class="table-shell">
      <div class="table-toolbar">
        <div class="toolbar-copy">
          <h2>{{ $t('nats.connectionsTitle') }}</h2>
          <p class="section-note">{{ $t('nats.connectionsNote') }}</p>
        </div>
        <div class="filters">
          <el-select v-model="filters.sort" class="filter-sort" @change="search">
            <el-option
              v-for="opt in sortOptions"
              :key="opt.value"
              :label="$t(opt.label)"
              :value="opt.value"
            />
          </el-select>
        </div>
      </div>

      <el-table
        v-if="!isPhone"
        v-loading="loadingConns"
        :data="connections.items"
        class="clean-table"
        :scrollbar-always-on="false"
        @row-click="openDetail"
      >
        <el-table-column :label="$t('broker.type')" width="80">
          <template #default="{ row }">
            <el-tag size="small" effect="plain" type="info">{{ typeLabel(row.type) }}</el-tag>
          </template>
        </el-table-column>
        <el-table-column :label="$t('broker.clientId')" min-width="180">
          <template #default="{ row }">{{ row.clientId || row.name || '-' }}</template>
        </el-table-column>
        <el-table-column :label="$t('broker.address')" min-width="170">
          <template #default="{ row }">{{ fmtAddr(row.ip, row.port) }}</template>
        </el-table-column>
        <el-table-column :label="$t('broker.connectionAndLast')" min-width="180">
          <template #default="{ row }">
            <div class="time-stack">
              <el-tooltip
                :content="$t('broker.connectedAtAt', { time: fmtFull(row.start) })"
                placement="top"
              >
                <span class="time-row">
                  <span class="time-label">{{ $t('broker.connectedShort') }}</span>
                  <span class="time-value muted">{{ relativeTime(row.start) }}</span>
                </span>
              </el-tooltip>
              <el-tooltip
                :content="$t('broker.lastActivityAt', { time: fmtFull(row.lastActivity) })"
                placement="top"
              >
                <span class="time-row">
                  <span class="time-label">{{ $t('broker.activityShort') }}</span>
                  <span class="time-value">{{ relativeTime(row.lastActivity) }}</span>
                </span>
              </el-tooltip>
            </div>
          </template>
        </el-table-column>
        <el-table-column min-width="100" align="right">
          <template #header>
            <el-tooltip :content="$t('broker.inMsgsTip')" placement="top">
              <span class="header-tip">{{ $t('broker.uplink') }}</span>
            </el-tooltip>
          </template>
          <template #default="{ row }">
            <div class="cell-stack">
              <span>{{ num(row.inMsgs) }} msg</span>
              <span class="cell-sub">{{ fmtBytes(row.inBytes) }}</span>
            </div>
          </template>
        </el-table-column>
        <el-table-column min-width="100" align="right">
          <template #header>
            <el-tooltip :content="$t('broker.outMsgsTip')" placement="top">
              <span class="header-tip">{{ $t('broker.downlink') }}</span>
            </el-tooltip>
          </template>
          <template #default="{ row }">
            <div class="cell-stack">
              <span>{{ num(row.outMsgs) }} msg</span>
              <span class="cell-sub">{{ fmtBytes(row.outBytes) }}</span>
            </div>
          </template>
        </el-table-column>
        <el-table-column
          prop="subscriptions"
          :label="$t('broker.subscriptions')"
          min-width="90"
          align="right"
        />
      </el-table>

      <div v-else v-loading="loadingConns" class="conn-cards">
        <div
          v-for="(row, index) in connections.items"
          :key="row.cid || row.clientId || index"
          class="conn-card"
          role="button"
          tabindex="0"
          @click="openDetail(row)"
          @keydown.enter.prevent="openDetail(row)"
          @keydown.space.prevent="openDetail(row)"
        >
          <div class="conn-card-head">
            <span class="conn-card-id">{{ row.clientId || row.name || '-' }}</span>
            <el-tag size="small" effect="plain" type="info">{{ typeLabel(row.type) }}</el-tag>
          </div>
          <div class="conn-card-addr">{{ fmtAddr(row.ip, row.port) }}</div>
          <div class="conn-card-meta">
            <span>{{ $t('broker.activityShort') }} · {{ relativeTime(row.lastActivity) }}</span>
            <span>{{ $t('broker.subscriptions') }} · {{ row.subscriptions ?? '-' }}</span>
          </div>
          <div class="conn-card-traffic">
            <span>{{ $t('broker.uplink') }} · {{ num(row.inMsgs) }} msg / {{ fmtBytes(row.inBytes) }}</span>
            <span>{{ $t('broker.downlink') }} · {{ num(row.outMsgs) }} msg / {{ fmtBytes(row.outBytes) }}</span>
          </div>
        </div>
        <el-empty
          v-if="connections.items.length === 0"
          :image-size="80"
          :description="$t('broker.noConnections')"
        />
      </div>

      <div class="pager">
        <el-pagination
          v-model:current-page="filters.page"
          v-model:page-size="filters.pageSize"
          :total="connections.total"
          :page-sizes="[10, 20, 50, 100, 200]"
          layout="total, sizes, prev, pager, next"
          background
          @current-change="onPageChange"
          @size-change="search"
        />
      </div>
    </section>
    </section>

    <el-drawer v-model="drawer.open" :size="isPhone ? '100%' : '540px'" :title="$t('broker.detail')">
      <div v-loading="drawer.loading" class="drawer-body">
        <el-alert
          v-if="drawer.closed"
          type="warning"
          :closable="false"
          :title="$t('broker.connectionClosed')"
        />
        <el-alert
          v-else-if="drawer.failed"
          type="error"
          :closable="false"
          :title="$t('broker.loadFailed')"
        />
        <template v-else-if="drawer.detail">
          <el-descriptions :column="1" border size="small">
            <el-descriptions-item :label="$t('broker.type')">
              {{ drawer.detail.type || '-' }}
            </el-descriptions-item>
            <el-descriptions-item v-if="drawer.detail.clientId" :label="$t('broker.clientId')">
              {{ drawer.detail.clientId }}
            </el-descriptions-item>
            <el-descriptions-item v-if="drawer.detail.name" :label="$t('broker.name')">
              {{ drawer.detail.name }}
            </el-descriptions-item>
            <el-descriptions-item :label="$t('broker.address')">
              {{ fmtAddr(drawer.detail.ip, drawer.detail.port) }}
            </el-descriptions-item>
            <el-descriptions-item label="CID">{{ drawer.detail.cid }}</el-descriptions-item>
            <el-descriptions-item :label="$t('broker.connectedAt')">
              {{ relativeTime(drawer.detail.start) }}
              <span class="cell-sub">({{ fmtFull(drawer.detail.start) }})</span>
            </el-descriptions-item>
            <el-descriptions-item :label="$t('broker.lastActivity')">
              {{ relativeTime(drawer.detail.lastActivity) }}
              <span class="cell-sub">({{ fmtFull(drawer.detail.lastActivity) }})</span>
            </el-descriptions-item>
            <el-descriptions-item :label="$t('broker.inMsgs')">
              {{ num(drawer.detail.inMsgs) }}
            </el-descriptions-item>
            <el-descriptions-item :label="$t('broker.outMsgs')">
              {{ num(drawer.detail.outMsgs) }}
            </el-descriptions-item>
            <el-descriptions-item :label="$t('broker.inBytes')">
              {{ num(drawer.detail.inBytes) }}
            </el-descriptions-item>
            <el-descriptions-item :label="$t('broker.outBytes')">
              {{ num(drawer.detail.outBytes) }}
            </el-descriptions-item>
            <el-descriptions-item :label="$t('broker.pending')">
              {{ num(drawer.detail.pending) }}
            </el-descriptions-item>
            <el-descriptions-item :label="$t('broker.idle')">
              {{ drawer.detail.idle || '-' }}
            </el-descriptions-item>
            <el-descriptions-item :label="$t('broker.uptime')">
              {{ drawer.detail.uptime || '-' }}
            </el-descriptions-item>
            <el-descriptions-item :label="$t('broker.rtt')">
              {{ drawer.detail.rtt || '-' }}
            </el-descriptions-item>
            <el-descriptions-item :label="$t('broker.subscriptions')">
              {{ drawer.detail.subscriptionCount }}
            </el-descriptions-item>
          </el-descriptions>
          <p class="empty-hint">{{ $t('broker.metricNote') }}</p>
          <p class="empty-hint">{{ $t('broker.cidNote') }}</p>

          <h4>{{ $t('broker.normalSubscriptions') }} ({{ drawer.detail.subscriptions.length }})</h4>
          <ul class="sub-list">
            <li v-for="s in drawer.detail.subscriptions" :key="s">{{ s }}</li>
          </ul>
          <p v-if="drawer.detail.subscriptions.length === 0" class="empty-hint">
            {{ $t('broker.noSubscriptions') }}
          </p>

          <h4>{{ $t('broker.internalSubscriptions') }} ({{ drawer.detail.internalSubscriptions.length }})</h4>
          <ul class="sub-list internal">
            <li v-for="s in drawer.detail.internalSubscriptions" :key="s">{{ s }}</li>
          </ul>
        </template>
      </div>
    </el-drawer>
  </div>
</template>

<script setup>
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from "vue";
import dayjs from "dayjs";
import { useI18n } from "vue-i18n";
import useMediaQuery from "@/reactives/useMediaQuery";
import LineChart from "@/components/monitor/LineChart.vue";
import {
  getBrokerConnection,
  getBrokerConnections,
  getNATSOverview,
} from "@/apis";

const { t } = useI18n();
const isPhone = useMediaQuery("(max-width: 640px)");

const nats = ref(null);
const loadingOverview = ref(false);
const range = ref("6h");
const refreshSeconds = ref(30);
const connections = reactive({ items: [], total: 0 });
const nowTick = ref(Date.now());
const loadingConns = ref(false);
const filters = reactive({ sort: "uptime", page: 1, pageSize: 10 });
const sortOptions = [
  { value: "start", label: "broker.sortStart" },
  { value: "subs", label: "broker.sortSubs" },
  { value: "pending", label: "broker.sortPending" },
  { value: "msgs_to", label: "broker.sortOutMsgs" },
  { value: "msgs_from", label: "broker.sortInMsgs" },
  { value: "bytes_to", label: "broker.sortOutBytes" },
  { value: "bytes_from", label: "broker.sortInBytes" },
  { value: "last", label: "broker.sortLast" },
  { value: "idle", label: "broker.sortIdle" },
  { value: "uptime", label: "broker.sortUptime" },
  { value: "rtt", label: "broker.sortRtt" },
];
const drawer = reactive({
  open: false,
  loading: false,
  detail: null,
  closed: false,
  failed: false,
});
let connectionsReqId = 0;
let detailReqId = 0;
let refreshTimer = null;
let tickTimer = null;

const server = computed(() => nats.value?.server || null);
const serverAvailable = computed(() => nats.value?.serverAvailable === true);
const serverSeries = computed(() => server.value?.series || []);
const sampledAtText = computed(() => {
  const at = server.value?.sampledAt || bridge.value?.time;
  return t("common.sampledAt", { time: at ? dayjs(at).format("HH:mm:ss") : "-" });
});
const bridge = computed(() => nats.value?.bridge?.current || null);
const bridgeSeries = computed(() => nats.value?.bridge?.series || []);
const jetStream = computed(() => nats.value?.jetStream === true);
const modeLabel = computed(() =>
  nats.value?.mode === "external" ? t("nats.external") : t("nats.embedded")
);
const dropReasonText = computed(() => {
  const reasons = bridge.value?.droppedByReason || {};
  const parts = Object.entries(reasons)
    .filter(([, v]) => v > 0)
    .map(([k, v]) => `${t(`nats.reason_${k}`)} ${num(v)}`);
  return parts.join(" · ") || "-";
});

const typeLabel = (type) => {
  switch (type) {
    case "Client":
      return t("nats.typeClient");
    case "Router":
      return t("nats.typeRouter");
    case "Leaf":
      return t("nats.typeLeaf");
    case "Gateway":
      return t("nats.typeGateway");
    default:
      return type || "-";
  }
};

const fmtFull = (v) => (v ? dayjs(v).format("YYYY-MM-DD HH:mm:ss") : "-");
const relativeTime = (v) => {
  if (!v) return "-";
  const seconds = Math.max(0, Math.floor((nowTick.value - dayjs(v).valueOf()) / 1000));
  if (seconds < 60) return t("broker.justNow");
  if (seconds < 3600) return t("broker.minutesAgo", { n: Math.floor(seconds / 60) });
  if (seconds < 86400) return t("broker.hoursAgo", { n: Math.floor(seconds / 3600) });
  return t("broker.daysAgo", { n: Math.floor(seconds / 86400) });
};
const num = (v) => Number(v ?? 0).toLocaleString();
const fmtBytes = (v) => {
  const n = Number(v ?? 0);
  if (n >= 1024 * 1024) return `${(n / 1024 / 1024).toFixed(1)} MB`;
  if (n >= 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${n} B`;
};
const fmtAddr = (ip, port) => {
  if (!ip) return "-";
  return `${ip.includes(":") ? `[${ip}]` : ip}${port ? `:${port}` : ""}`;
};

const loadOverview = async (silent = false) => {
  if (!silent) loadingOverview.value = true;
  try {
    nats.value = (await getNATSOverview(range.value)).data;
  } catch (error) {
    // The request interceptor already reports the failure; keep the previous data.
  } finally {
    if (!silent) loadingOverview.value = false;
  }
};

const loadConnections = async (silent = false) => {
  const reqId = ++connectionsReqId;
  if (!silent) loadingConns.value = true;
  try {
    const res = await getBrokerConnections({
      sort: filters.sort,
      page: filters.page,
      pageSize: filters.pageSize,
    });
    if (reqId !== connectionsReqId) return;
    connections.items = res.data.items || [];
    connections.total = res.data.total || 0;
  } catch (error) {
    // Keep the previous page; the interceptor reports the failure.
  } finally {
    if (reqId === connectionsReqId && !silent) loadingConns.value = false;
  }
};

const search = () => {
  filters.page = 1;
  loadConnections();
};
const onPageChange = () => loadConnections();

const openDetail = async (row) => {
  const reqId = ++detailReqId;
  drawer.open = true;
  drawer.loading = true;
  drawer.detail = null;
  drawer.closed = false;
  drawer.failed = false;
  try {
    const res = await getBrokerConnection(row.cid);
    if (reqId !== detailReqId) return;
    drawer.detail = res.data;
  } catch (error) {
    if (reqId !== detailReqId) return;
    drawer.closed = error?.response?.status === 404;
    drawer.failed = !drawer.closed;
  } finally {
    if (reqId === detailReqId) drawer.loading = false;
  }
};

const refreshAll = (silent = false) => {
  loadOverview(silent);
  loadConnections(silent);
};
const stopAutoRefresh = () => {
  if (refreshTimer) clearInterval(refreshTimer);
  refreshTimer = null;
};
const startAutoRefresh = () => {
  stopAutoRefresh();
  if (!refreshSeconds.value) return;
  refreshTimer = setInterval(() => {
    if (document.hidden || loadingOverview.value || loadingConns.value) return;
    refreshAll(true);
  }, refreshSeconds.value * 1000);
};

watch(refreshSeconds, startAutoRefresh);
watch(range, () => loadOverview());
onMounted(() => {
  refreshAll();
  startAutoRefresh();
  tickTimer = setInterval(() => {
    nowTick.value = Date.now();
  }, 30 * 1000);
});
onBeforeUnmount(() => {
  stopAutoRefresh();
  if (tickTimer) clearInterval(tickTimer);
  tickTimer = null;
});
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
    font-size: 22px;
  }

  p {
    margin: 0;
    color: var(--el-text-color-secondary);
  }
}

.overview-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(200px, 1fr));
  gap: 12px;
  margin-bottom: 18px;
}

.overview-card {
  background: var(--el-bg-color);
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 8px;
  padding: 14px 16px;
}

.card-label {
  color: var(--el-text-color-secondary);
  font-size: 12px;
  margin-bottom: 6px;
}

.card-value {
  font-size: 18px;
  font-weight: 600;
  word-break: break-all;
}

.card-note {
  color: var(--el-text-color-secondary);
  font-size: 12px;
  margin-top: 4px;
}

.charts {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 12px;
  margin-bottom: 18px;
}

@media (max-width: 900px) {
  .broker-view {
    padding: 0;
  }

  .workspace-toolbar {
    flex-direction: column;
  }

  .toolbar-actions {
    flex-wrap: wrap;
  }

  .charts {
    grid-template-columns: 1fr;
  }

  .table-toolbar {
    flex-direction: column;
    align-items: stretch;
  }

  .filters {
    flex-wrap: wrap;
  }

  .filter-client,
  .filter-sort {
    flex: 1;
    width: auto;
    min-width: 160px;
  }
}

@media (max-width: 640px) {
  .workspace-toolbar {
    gap: 10px;
    margin-bottom: 12px;

    h1 {
      font-size: 20px;
    }
  }

  .toolbar-actions {
    gap: 6px;
  }

  .refresh-label {
    display: none;
  }

  .overview-grid {
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 8px;
    margin-bottom: 12px;
  }

  .overview-card {
    padding: 10px 12px;
  }

  .card-value {
    font-size: 16px;
  }

  .charts {
    gap: 8px;
    margin-bottom: 12px;
  }

  .axis-y {
    width: 36px;
    height: 110px;
  }

  .chart {
    height: 110px;
  }

  .table-shell {
    padding: 12px;
  }

  .filters {
    flex-direction: column;
  }

  .filter-client,
  .filter-sort {
    width: 100%;
    min-width: 0;
  }

  .filters .el-button {
    width: 100%;
  }

  .pager {
    justify-content: center;
  }

  :deep(.el-pagination__sizes) {
    display: none;
  }

  .conn-cards {
    display: flex;
    flex-direction: column;
    gap: 8px;
    min-height: 120px;
  }

  .conn-card {
    display: flex;
    flex-direction: column;
    gap: 6px;
    width: 100%;
    padding: 12px;
    border: 1px solid var(--el-border-color-lighter);
    border-radius: 8px;
    background: var(--el-bg-color);
    color: inherit;
    font: inherit;
    text-align: left;
    cursor: pointer;
  }

  .conn-card:active {
    background: var(--el-fill-color-light);
  }

  .conn-card-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
  }

  .conn-card-id {
    font-size: 14px;
    font-weight: 600;
    word-break: break-all;
  }

  .conn-card-addr {
    color: var(--el-text-color-secondary);
    font-size: 12px;
    word-break: break-all;
  }

  .conn-card-meta,
  .conn-card-traffic {
    display: flex;
    flex-wrap: wrap;
    gap: 4px 14px;
    color: var(--el-text-color-secondary);
    font-size: 12px;
  }
}

.chart-card {
  background: var(--el-bg-color);
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 8px;
  padding: 12px 16px 8px;
}

.chart-head {
  display: flex;
  justify-content: space-between;
  font-size: 13px;
  margin-bottom: 6px;
}

.chart-unit {
  color: var(--el-text-color-secondary);
}

.chart-body {
  display: flex;
  gap: 6px;
}

.axis-y {
  width: 48px;
  height: 140px;
  display: flex;
  flex-direction: column;
  justify-content: space-between;
  align-items: flex-end;
  padding: 2px 0 8px;
  font-size: 10px;
  color: var(--el-text-color-secondary);
}

.chart-wrap {
  position: relative;
  flex: 1;
  min-width: 0;
  touch-action: pan-y;
}

.chart {
  display: block;
  width: 100%;
  height: 140px;
}

.axis-x {
  display: flex;
  justify-content: space-between;
  margin-top: 2px;
  font-size: 10px;
  color: var(--el-text-color-secondary);
}

.crosshair {
  stroke: var(--el-text-color-secondary);
  stroke-width: 0.6;
  stroke-dasharray: 3 3;
}

.chart-tip {
  position: absolute;
  top: 2px;
  padding: 4px 8px;
  background: var(--el-bg-color-overlay);
  border: 1px solid var(--el-border-color-light);
  border-radius: 4px;
  box-shadow: var(--el-box-shadow-light);
  font-size: 12px;
  white-space: nowrap;
  pointer-events: none;
  z-index: 2;
}

.tip-time {
  color: var(--el-text-color-secondary);
  font-size: 11px;
}

.cell-stack {
  display: flex;
  flex-direction: column;
  line-height: 1.3;
}

.time-stack {
  display: grid;
  gap: 1px;
  justify-items: start;
}

.time-row {
  display: inline-grid;
  grid-template-columns: 28px auto;
  column-gap: 6px;
  align-items: center;
  width: fit-content;
}

.time-label {
  color: var(--el-text-color-secondary);
  font-size: 11px;
}

.time-value {
  font-size: 12px;
}

.time-value.muted {
  color: var(--el-text-color-secondary);
}

.cell-sub {
  color: var(--el-text-color-secondary);
  font-size: 12px;
}

.cell-relative {
  cursor: help;
}

.grid-line {
  stroke: var(--el-border-color-lighter);
  stroke-width: 0.5;
}

.chart-line {
  fill: none;
  stroke: var(--el-color-primary);
  stroke-width: 1.4;
}

.byte-line {
  stroke: var(--el-color-success);
}

.chart-dot {
  fill: var(--el-color-primary);
}

.byte-dot {
  fill: var(--el-color-success);
}

.refresh-label {
  font-size: 12px;
  color: var(--el-text-color-secondary);
}

.refresh-select {
  width: 100px;
}

.chart-note {
  grid-column: 1 / -1;
  margin: 0;
  color: var(--el-text-color-secondary);
  font-size: 12px;
}

.table-shell {
  background: var(--el-bg-color);
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 8px;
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

.header-tip {
  border-bottom: 1px dashed var(--el-border-color);
  cursor: help;
}

.filters {
  display: flex;
  gap: 8px;
}

.filter-client {
  width: 220px;
}

.filter-sort {
  width: 240px;
}

.pager {
  display: flex;
  justify-content: flex-end;
  margin-top: 12px;
}

.drawer-body h4 {
  margin: 20px 0 8px;
}

.sub-list {
  margin: 0;
  padding-left: 18px;
  font-family: var(--el-font-family-mono, monospace);
  font-size: 12px;
  word-break: break-all;

  li {
    margin-bottom: 4px;
  }

  &.internal {
    color: var(--el-text-color-secondary);
  }
}

.empty-hint {
  color: var(--el-text-color-secondary);
  font-size: 12px;
}

:deep(.clean-table .el-table__row) {
  cursor: pointer;
}

:deep(.clean-table .el-table__cell) {
  padding-top: 4px;
  padding-bottom: 4px;
}
.range-select {
  width: 128px;
}

.sampled-at {
  color: var(--el-text-color-secondary);
  font-size: 12px;
  white-space: nowrap;
}

.server-grid {
  grid-template-columns: repeat(3, minmax(0, 1fr));
}

@media (max-width: 1100px) {
  .server-grid {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}

.section-card {
  margin-bottom: 26px;
}

.section-head {
  padding-bottom: 10px;
  margin-bottom: 12px;
  border-bottom: 1px solid var(--el-border-color-lighter);
}

.section-head h2 {
  margin: 0;
  font-size: 16px;
}

.section-head h2::before {
  content: "";
  display: inline-block;
  width: 3px;
  height: 14px;
  margin-right: 8px;
  border-radius: 2px;
  background: var(--el-color-primary);
  vertical-align: -2px;
}

.section-head .section-note {
  margin: 2px 0 0;
}

.section-card .overview-grid {
  margin-bottom: 0;
}

.section-card .charts {
  margin-top: 12px;
  margin-bottom: 0;
}

.section-card .table-shell {
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 8px;
  background: var(--el-bg-color);
  padding: 16px;
  margin-top: 18px;
}

.server-alert {
  margin: 16px 0;
}

.section-note {
  margin: -4px 0 10px;
  color: var(--el-text-color-secondary);
  font-size: 12px;
}

.table-toolbar .toolbar-copy {
  display: flex;
  flex-direction: column;
  gap: 2px;
}

.table-toolbar .toolbar-copy h2 {
  margin: 0;
}

.table-toolbar .toolbar-copy .section-note {
  margin: 0;
}

.card-value small {
  color: var(--el-text-color-secondary);
  font-weight: 400;
}

</style>
