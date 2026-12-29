<template>
  <div class="broker-view">
    <header class="workspace-toolbar">
      <div class="toolbar-copy">
        <h1>{{ $t('broker.title') }}</h1>
        <span v-if="overview?.sampledAt" class="sampled-inline">
          {{ fmt(overview?.sampledAt) }}
        </span>
      </div>
      <div class="toolbar-actions">
        <el-select v-model="refreshSeconds" size="small" class="refresh-select">
          <el-option :value="0" :label="$t('broker.refreshOff')" />
          <el-option
            v-for="n in [15, 30, 60]"
            :key="n"
            :value="n"
            :label="$t('broker.seconds', { n })"
          />
        </el-select>
        <el-button
          size="small"
          :loading="loadingOverview"
          icon="Refresh"
          :title="$t('common.refresh')"
          :aria-label="$t('common.refresh')"
          class="refresh-btn"
          @click="refreshAll()"
        />
      </div>
    </header>

    <section class="overview-grid">
      <div class="overview-card">
        <div class="card-label">{{ isCluster ? $t('broker.cluster') : $t('broker.node') }}</div>
        <div class="card-value">
          {{ isCluster ? $t('broker.nodeCountValue', { n: overview?.cluster?.nodeCount || 0 }) : (overview?.node || '-') }}
        </div>
        <div class="card-note">
          NATS {{ overview?.version || '-' }}
          <template v-if="activeResources?.uptime"> · {{ activeResources.uptime }}</template>
        </div>
      </div>
      <div class="overview-card">
        <div class="card-label">{{ $t('broker.onlineConnections') }}</div>
        <div class="card-value">{{ num(activeConnections) }}</div>
        <div class="card-note">
          <template v-if="activeResources?.subscriptions != null">
            {{ $t('broker.subsCount', { n: num(activeResources.subscriptions) }) }}
          </template>
          <template v-else>{{ $t('broker.onlineConnectionsNote') }}</template>
        </div>
      </div>
      <div class="overview-card">
        <div class="card-label">{{ $t('broker.resources') }}</div>
        <div class="card-value">{{ resourceValueText }}</div>
        <div class="card-note">
          <span>{{ resourceScopeNote }}</span>
          <span v-if="activeResources?.slowConsumers > 0" class="card-note-warn">
            · {{ $t('broker.slowConsumers') }} {{ num(activeResources.slowConsumers) }}
          </span>
        </div>
      </div>
      <div class="overview-card">
        <div class="card-label">{{ $t('broker.consumer') }}</div>
        <div class="card-value">{{ consumerText }}</div>
        <div class="card-note">{{ overview?.consumer?.stream || '$MQTT_msgs' }}</div>
      </div>
    </section>

    <div v-if="isCluster && clusterNodes.length > 0" class="node-strip" role="tablist">
      <button
        type="button"
        role="tab"
        :aria-selected="!filters.node"
        class="node-pill"
        :class="{ 'is-active': !filters.node }"
        @click="toggleNodeFilter('')"
      >
        <span class="node-pill-name">{{ $t('broker.allNodes') }}</span>
        <span class="node-pill-count">{{ num(overview?.cluster?.connections ?? overview?.connections) }}</span>
      </button>
      <el-tooltip
        v-for="item in clusterNodes"
        :key="item.serverId || item.node"
        :content="nodeTooltip(item)"
        placement="top"
      >
        <button
          type="button"
          role="tab"
          :aria-selected="filters.node === item.node"
          class="node-pill"
          :class="{ 'is-active': filters.node === item.node }"
          @click="toggleNodeFilter(item.node)"
        >
          <span class="node-pill-name">{{ item.node }}</span>
          <span class="node-pill-count">{{ num(item.connections) }}</span>
          <span v-if="item.mem > 0" class="node-pill-meta">{{ fmtBytes(item.mem) }}</span>
          <span v-if="item.cpu > 0" class="node-pill-meta">{{ fmtCpu(item.cpu) }}</span>
          <span v-if="item.slowConsumers > 0" class="node-pill-warn">! {{ num(item.slowConsumers) }}</span>
        </button>
      </el-tooltip>
    </div>

    <section class="charts">
      <div class="chart-card">
        <div class="chart-head">
          <span>{{ $t('broker.msgRate') }}</span>
          <span class="chart-unit">msg/s</span>
        </div>
        <div class="chart-body">
          <div class="axis-y">
            <span>{{ msgAxis.max }}</span>
            <span>{{ msgAxis.mid }}</span>
            <span>0</span>
          </div>
          <div
            class="chart-wrap"
            @pointerdown="onChartMove($event, 'msgRate')"
            @pointermove="onChartMove($event, 'msgRate')"
            @pointerleave="hoverState.msgRate = null"
          >
            <svg class="chart" viewBox="0 0 600 100" preserveAspectRatio="none" role="img">
              <line v-for="y in chartGrid" :key="y" x1="0" :y1="y" x2="600" :y2="y" class="grid-line" />
              <polyline
                v-for="(seg, i) in msgChart.segments"
                :key="i"
                :points="seg"
                class="chart-line"
              />
              <circle
                v-for="(pt, i) in msgChart.singlePoints"
                :key="'p' + i"
                :cx="pt[0]"
                :cy="pt[1]"
                r="1.6"
                class="chart-dot"
              />
              <line
                v-if="hoverState.msgRate"
                :x1="hoverState.msgRate.x"
                y1="4"
                :x2="hoverState.msgRate.x"
                y2="96"
                class="crosshair"
              />
              <circle
                v-if="hoverState.msgRate && hoverState.msgRate.y !== null"
                :cx="hoverState.msgRate.x"
                :cy="hoverState.msgRate.y"
                r="2.5"
                class="chart-dot"
              />
            </svg>
            <div class="axis-x"><span>{{ rangeStart }}</span><span>{{ rangeEnd }}</span></div>
            <div
              v-if="hoverState.msgRate"
              class="chart-tip"
              :style="tipStyle(hoverState.msgRate.xPct)"
            >
              <div class="tip-time">{{ hoverState.msgRate.time }}</div>
              <div>{{ hoverState.msgRate.value ?? '—' }}</div>
            </div>
          </div>
        </div>
      </div>

      <div class="chart-card">
        <div class="chart-head">
          <span>{{ $t('broker.byteRate') }}</span>
          <span class="chart-unit">{{ byteUnit.label }}</span>
        </div>
        <div class="chart-body">
          <div class="axis-y">
            <span>{{ byteAxis.max }}</span>
            <span>{{ byteAxis.mid }}</span>
            <span>0</span>
          </div>
          <div
            class="chart-wrap"
            @pointerdown="onChartMove($event, 'byteRate')"
            @pointermove="onChartMove($event, 'byteRate')"
            @pointerleave="hoverState.byteRate = null"
          >
            <svg class="chart" viewBox="0 0 600 100" preserveAspectRatio="none" role="img">
              <line v-for="y in chartGrid" :key="y" x1="0" :y1="y" x2="600" :y2="y" class="grid-line" />
              <polyline
                v-for="(seg, i) in byteChart.segments"
                :key="i"
                :points="seg"
                class="chart-line byte-line"
              />
              <circle
                v-for="(pt, i) in byteChart.singlePoints"
                :key="'b' + i"
                :cx="pt[0]"
                :cy="pt[1]"
                r="1.6"
                class="chart-dot byte-dot"
              />
              <line
                v-if="hoverState.byteRate"
                :x1="hoverState.byteRate.x"
                y1="4"
                :x2="hoverState.byteRate.x"
                y2="96"
                class="crosshair"
              />
              <circle
                v-if="hoverState.byteRate && hoverState.byteRate.y !== null"
                :cx="hoverState.byteRate.x"
                :cy="hoverState.byteRate.y"
                r="2.5"
                class="chart-dot byte-dot"
              />
            </svg>
            <div class="axis-x"><span>{{ rangeStart }}</span><span>{{ rangeEnd }}</span></div>
            <div
              v-if="hoverState.byteRate"
              class="chart-tip"
              :style="tipStyle(hoverState.byteRate.xPct)"
            >
              <div class="tip-time">{{ hoverState.byteRate.time }}</div>
              <div>{{ hoverState.byteRate.value ?? '—' }}</div>
            </div>
          </div>
        </div>
      </div>

      <p class="chart-note">
        {{ chartScopeText }}
      </p>
    </section>

    <section class="table-shell">
      <div class="table-toolbar">
        <h2>{{ $t('broker.connections') }}</h2>
        <div class="filters">
          <el-select
            v-model="filters.type"
            :placeholder="$t('broker.allTypes')"
            clearable
            class="filter-type"
            @change="search"
            @clear="search"
          >
            <el-option value="mqtt" label="MQTT" />
            <el-option value="nats" label="NATS" />
          </el-select>
          <el-input
            v-model="filters.clientId"
            :placeholder="isCluster ? $t('broker.searchClientIdCluster') : $t('broker.searchClientId')"
            clearable
            class="filter-client"
            @keyup.enter="searchByClient"
            @clear="search"
          />
          <el-select v-model="filters.sort" class="filter-sort" @change="search">
            <el-option
              v-for="opt in sortOptions"
              :key="opt.value"
              :label="$t(opt.label)"
              :value="opt.value"
            />
          </el-select>
          <el-button type="primary" icon="Search" @click="searchByClient">
            {{ $t('common.search') }}
          </el-button>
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
            <el-tag size="small" effect="plain" :type="row.type === 'mqtt' ? 'success' : 'info'">
              {{ row.type || '-' }}
            </el-tag>
          </template>
        </el-table-column>
        <el-table-column v-if="isCluster && !filters.node" :label="$t('broker.nodeCol')" min-width="110">
          <template #default="{ row }">{{ row.node || '-' }}</template>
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
          min-width="90"
          align="right"
        >
          <template #header>
            <el-tooltip :content="$t('broker.subsTip')" placement="top">
              <span class="header-tip">{{ $t('broker.subscriptions') }}</span>
            </el-tooltip>
          </template>
        </el-table-column>
      </el-table>

      <div v-else v-loading="loadingConns" class="conn-cards">
        <div
          v-for="(row, index) in connections.items"
          :key="`${row.node || ''}:${row.cid || row.clientId || index}`"
          class="conn-card"
          role="button"
          tabindex="0"
          @click="openDetail(row)"
          @keydown.enter.prevent="openDetail(row)"
          @keydown.space.prevent="openDetail(row)"
        >
          <div class="conn-card-head">
            <span class="conn-card-id">{{ row.clientId || row.name || '-' }}</span>
            <span class="conn-card-tags">
              <el-tag v-if="isCluster && !filters.node && row.node" size="small" effect="plain">
                {{ row.node }}
              </el-tag>
              <el-tag size="small" effect="plain" :type="row.type === 'mqtt' ? 'success' : 'info'">
                {{ row.type || '-' }}
              </el-tag>
            </span>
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
          :page-sizes="[20, 50, 100, 200]"
          layout="total, sizes, prev, pager, next"
          background
          @current-change="onPageChange"
          @size-change="search"
        />
      </div>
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
          <div v-if="drawer.detail.type === 'mqtt' && drawer.detail.clientId" class="drawer-quick-link">
            <el-button type="primary" link icon="TopRight" @click="goToThing(drawer.detail.clientId)">
              {{ $t('broker.viewThing') }}
            </el-button>
          </div>
          <el-descriptions :column="1" border size="small">
            <el-descriptions-item :label="$t('broker.type')">
              {{ drawer.detail.type || '-' }}
            </el-descriptions-item>
            <el-descriptions-item v-if="drawer.detail.node" :label="$t('broker.nodeCol')">
              {{ drawer.detail.node }}
            </el-descriptions-item>
            <el-descriptions-item v-if="drawer.detail.account" :label="$t('broker.account')">
              {{ drawer.detail.account }}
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
              <template v-if="drawer.detail.internalSubscriptions?.length">
                {{
                  $t('broker.subsBreakdown', {
                    normal: drawer.detail.subscriptions.length,
                    internal: drawer.detail.internalSubscriptions.length,
                    total: drawer.detail.subscriptionCount,
                  })
                }}
              </template>
              <template v-else>{{ drawer.detail.subscriptionCount }}</template>
            </el-descriptions-item>
          </el-descriptions>
          <p class="empty-hint">{{ $t('broker.metricNote') }}</p>
          <p class="empty-hint">{{ $t('broker.cidNote') }}</p>

          <h4>
            {{
              drawer.detail.type === 'mqtt'
                ? $t('broker.mqttSubscriptions')
                : $t('broker.natsSubscriptions')
            }}
            ({{ drawer.detail.subscriptions.length }})
          </h4>
          <ul class="sub-list">
            <li v-for="s in drawer.detail.subscriptions" :key="s" class="sub-item">
              <el-tooltip
                v-if="drawer.detail.type === 'mqtt'"
                :content="$t('broker.natsSubjectTip', { subject: s })"
                placement="top"
              >
                <span class="sub-topic">{{ formatMqttTopic(s) }}</span>
              </el-tooltip>
              <template v-else>{{ s }}</template>
              <span
                v-if="drawer.detail.type === 'mqtt' && drawer.detail.subscriptionQos?.[s] != null"
                class="sub-qos"
              >
                QoS {{ drawer.detail.subscriptionQos[s] }}
              </span>
            </li>
          </ul>
          <p v-if="drawer.detail.subscriptions.length === 0" class="empty-hint">
            {{ $t('broker.noSubscriptions') }}
          </p>

          <details v-if="drawer.detail.internalSubscriptions?.length" class="internal-subs">
            <summary>
              {{ $t('broker.internalSubscriptions') }} ({{ drawer.detail.internalSubscriptions.length }})
            </summary>
            <p class="empty-hint">{{ $t('broker.internalSubsNote') }}</p>
            <ul class="sub-list internal">
              <li v-for="s in drawer.detail.internalSubscriptions" :key="s">{{ s }}</li>
            </ul>
          </details>
        </template>
      </div>
    </el-drawer>
  </div>
</template>

<script setup>
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import dayjs from "dayjs";
import { useI18n } from "vue-i18n";
import useMediaQuery from "@/reactives/useMediaQuery";
import {
  getBrokerConnection,
  getBrokerConnections,
  getBrokerOverview,
} from "@/apis";

const { t } = useI18n();
const route = useRoute();
const router = useRouter();
const isPhone = useMediaQuery("(max-width: 640px)");

const overview = ref(null);
const loadingOverview = ref(false);
const connections = reactive({ items: [], total: 0 });
const nowTick = ref(Date.now());
const loadingConns = ref(false);
const refreshSeconds = ref(30);
const filters = reactive({
  node: "",
  type: "",
  clientId: "",
  sort: "uptime",
  page: 1,
  pageSize: 20,
});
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
let overviewReqId = 0;
let connectionsReqId = 0;
let detailReqId = 0;
let refreshTimer = null;
let tickTimer = null;

const PLOT_TOP = 4;
const PLOT_BOTTOM = 96;
const chartGrid = [PLOT_TOP, (PLOT_TOP + PLOT_BOTTOM) / 2, PLOT_BOTTOM];
const hoverState = reactive({ msgRate: null, byteRate: null });

const fmt = (v) => (v ? dayjs(v).format("MM-DD HH:mm:ss") : "-");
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
const unitOf = (max, base, step) => {
  if (max >= step * step) return { div: step * step, label: `M${base}` };
  if (max >= step) return { div: step, label: `k${base}` };
  return { div: 1, label: base };
};
const scaled = (v, div) => (v / div).toFixed(v / div >= 100 ? 0 : 1);
const axisNum = (v) => (v >= 10 ? Math.round(v).toLocaleString() : v.toFixed(1));
const fmtBytes = (v) => {
  const n = Number(v ?? 0);
  if (n >= 1024 * 1024) return `${(n / 1024 / 1024).toFixed(1)} MB`;
  if (n >= 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${n} B`;
};
const fmtCpu = (v) => `${Number(v ?? 0).toFixed(1)}%`;
const fmtAddr = (ip, port) => {
  if (!ip) return "-";
  return `${ip.includes(":") ? `[${ip}]` : ip}${port ? `:${port}` : ""}`;
};
const formatMqttTopic = (subject) => {
  if (!subject) return "-";
  if (subject === ">") return "#";
  const tokens = subject.split(".");
  return tokens
    .map((tok, i) => {
      if (tok === ">" && i === tokens.length - 1) return "#";
      if (tok === "*") return "+";
      return tok;
    })
    .join("/");
};

const isCluster = computed(
  () => (overview.value?.cluster?.nodeCount || 0) > 1 || overview.value?.mode === "external_cluster"
);
const isClusterScope = computed(() => overview.value?.scope === "cluster");
const chartScopeText = computed(() => {
  if (overview.value?.selectedNode) {
    return t("broker.chartScopeNode", { node: overview.value.selectedNode });
  }
  return isClusterScope.value ? t("broker.chartScopeCluster") : t("broker.chartScope");
});
const clusterNodes = computed(() => overview.value?.cluster?.nodes || []);
const activeResources = computed(() => {
  if (overview.value?.resources) return overview.value.resources;
  const nodes = clusterNodes.value;
  if (!nodes.length) return null;
  const matched = filters.node
    ? nodes.filter((n) => n.node === filters.node || n.serverId === filters.node)
    : nodes;
  if (!matched.length) return null;
  return {
    mem: matched.reduce((sum, n) => sum + Number(n.mem || 0), 0),
    cpu: matched.reduce((sum, n) => sum + Number(n.cpu || 0), 0),
    cores: matched.reduce((sum, n) => sum + Number(n.cores || 0), 0),
    uptime: matched.length === 1 ? matched[0].uptime || "" : "",
    subscriptions: matched.reduce((sum, n) => sum + Number(n.subscriptions || 0), 0),
    slowConsumers: matched.reduce((sum, n) => sum + Number(n.slowConsumers || 0), 0),
    jsMem: matched.reduce((sum, n) => sum + Number(n.jsMem || 0), 0),
    jsStore: matched.reduce((sum, n) => sum + Number(n.jsStore || 0), 0),
  };
});
const activeConnections = computed(() => {
  if (filters.node) {
    const found = clusterNodes.value.find((n) => n.node === filters.node || n.serverId === filters.node);
    if (found) return found.connections;
  }
  return overview.value?.cluster?.connections ?? overview.value?.connections ?? 0;
});
const resourceValueText = computed(() => {
  const r = activeResources.value;
  if (!r) return "-";
  return `${fmtBytes(r.mem)} · CPU ${fmtCpu(r.cpu)}`;
});
const resourceScopeNote = computed(() => {
  const parts = [];
  if (overview.value?.selectedNode) {
    parts.push(t("broker.resourcesNodeNote", { node: overview.value.selectedNode }));
  } else if (isCluster.value) {
    parts.push(t("broker.resourcesClusterNote"));
  } else {
    parts.push(t("broker.resourcesStandaloneNote"));
  }
  const r = activeResources.value;
  if (r?.cores > 0) parts.push(t("broker.cores", { n: r.cores }));
  if (r?.jsMem > 0) parts.push(`${t("broker.jsMem")} ${fmtBytes(r.jsMem)}`);
  if (r?.jsStore > 0) parts.push(`${t("broker.jsStorage")} ${fmtBytes(r.jsStore)}`);
  return parts.join(" · ");
});

const consumerText = computed(() => {
  const c = overview.value?.consumer;
  if (!c) return "-";
  if (c.state === "not_created") return t("broker.notCreated");
  if (c.state === "unknown") return t("broker.unknown");
  const limit = c.limitState === "unlimited" ? t("broker.unlimited") : num(c.limit);
  return `${num(c.usage)} / ${limit}`;
});

const makeChart = (key) => {
  const series = overview.value?.series || [];
  const values = series.map((p) => p[key]).filter((v) => v != null);
  const max = Math.max(1, ...values);
  const step = series.length > 1 ? 600 / (series.length - 1) : 600;
  const segments = [];
  const singlePoints = [];
  let current = [];
  const flush = () => {
    if (current.length === 1) singlePoints.push(current[0]);
    else if (current.length > 1) segments.push(current.map((p) => p.join(",")).join(" "));
    current = [];
  };
  const y = (v) => PLOT_BOTTOM - (v / max) * (PLOT_BOTTOM - PLOT_TOP);
  series.forEach((p, i) => {
    const v = p[key];
    if (v == null) {
      flush();
      return;
    }
    current.push([Number((i * step).toFixed(2)), Number(y(v).toFixed(2))]);
  });
  flush();
  return { segments, singlePoints, max };
};

const msgChart = computed(() => makeChart("msgRate"));
const byteChart = computed(() => makeChart("byteRate"));
const byteUnit = computed(() => unitOf(byteChart.value.max, "B/s", 1024));

const msgAxis = computed(() => ({
  max: axisNum(msgChart.value.max),
  mid: axisNum(msgChart.value.max / 2),
}));
const byteAxis = computed(() => ({
  max: scaled(byteChart.value.max, byteUnit.value.div),
  mid: scaled(byteChart.value.max / 2, byteUnit.value.div),
}));

const seriesStart = computed(() => overview.value?.series?.[0]?.time);
const seriesEnd = computed(() => {
  const series = overview.value?.series || [];
  return series[series.length - 1]?.time;
});
const rangeStart = computed(() => (seriesStart.value ? dayjs(seriesStart.value).format("HH:mm:ss") : "-"));
const rangeEnd = computed(() => (seriesEnd.value ? dayjs(seriesEnd.value).format("HH:mm:ss") : "-"));

const onChartMove = (event, key) => {
  const series = overview.value?.series || [];
  if (series.length === 0) return;
  const rect = event.currentTarget.getBoundingClientRect();
  const ratio = Math.min(1, Math.max(0, (event.clientX - rect.left) / rect.width));
  const index = Math.round(ratio * (series.length - 1));
  const point = series[index];
  const max = key === "msgRate" ? msgChart.value.max : byteChart.value.max;
  const raw = point[key];
  const x = series.length > 1 ? (index * 600) / (series.length - 1) : 0;
  hoverState[key] = {
    x,
    xPct: (x / 600) * 100,
    time: dayjs(point.time).format("HH:mm:ss"),
    y: raw == null ? null : PLOT_BOTTOM - (raw / max) * (PLOT_BOTTOM - PLOT_TOP),
    value:
      raw == null
        ? null
        : key === "byteRate"
          ? `${scaled(raw, byteUnit.value.div)} ${byteUnit.value.label}`
          : `${Number(raw).toLocaleString(undefined, { maximumFractionDigits: 1 })} msg/s`,
  };
};

const tipStyle = (xPct) => ({
  left: `${xPct}%`,
  transform:
    xPct > 82 ? "translateX(-100%)" : xPct < 18 ? "translateX(0)" : "translateX(-50%)",
});

const loadOverview = async (silent = false) => {
  const reqId = ++overviewReqId;
  if (!silent) loadingOverview.value = true;
  try {
    const res = await getBrokerOverview(filters.node ? { node: filters.node } : undefined);
    if (reqId !== overviewReqId) return;
    overview.value = res.data;
  } catch (error) {
    // The request interceptor already reports the failure; keep the previous data.
  } finally {
    if (reqId === overviewReqId && !silent) loadingOverview.value = false;
  }
};

const loadConnections = async (silent = false) => {
  const reqId = ++connectionsReqId;
  if (!silent) loadingConns.value = true;
  try {
    const res = await getBrokerConnections({
      node: filters.node || undefined,
      type: filters.type || undefined,
      clientId: filters.clientId || undefined,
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

const searchByClient = () => {
  filters.clientId = filters.clientId.trim();
  const nodeChanged = Boolean(filters.clientId && filters.node);
  if (filters.clientId) {
    filters.node = "";
    if (filters.type === "nats") filters.type = "";
  }
  if (nodeChanged) loadOverview();
  search();
};

const nodeTooltip = (item) => {
  const parts = [];
  if (item.mem > 0) parts.push(`${t("broker.memory")} ${fmtBytes(item.mem)}`);
  if (item.cpu > 0) parts.push(`CPU ${fmtCpu(item.cpu)}`);
  if (item.cores > 0) parts.push(t("broker.cores", { n: item.cores }));
  if (item.jsMem > 0) parts.push(`${t("broker.jsMem")} ${fmtBytes(item.jsMem)}`);
  if (item.jsStore > 0) parts.push(`${t("broker.jsStorage")} ${fmtBytes(item.jsStore)}`);
  if (item.uptime) parts.push(`${t("broker.uptime")} ${item.uptime}`);
  if (item.subscriptions > 0) parts.push(`${t("broker.subscriptions")} ${num(item.subscriptions)}`);
  if (item.slowConsumers > 0) parts.push(`${t("broker.slowConsumers")} ${num(item.slowConsumers)}`);
  return parts.join(" · ") || item.node;
};

const goToThing = (thingId) => {
  drawer.open = false;
  router.push(`/things/${encodeURIComponent(thingId)}`);
};

const toggleNodeFilter = (nodeName) => {
  filters.node = !nodeName || filters.node === nodeName ? "" : nodeName;
  filters.clientId = "";
  loadOverview();
  search();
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
    const res = await getBrokerConnection(row.cid, row.node ? { node: row.node } : undefined);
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
watch(
  () => route.query.clientId,
  (val) => {
    if (typeof val === "string" && val.trim()) {
      filters.clientId = val.trim();
      filters.node = "";
      filters.type = "";
      filters.page = 1;
      loadConnections();
    }
  }
);
onMounted(() => {
  if (typeof route.query.clientId === "string" && route.query.clientId.trim()) {
    filters.clientId = route.query.clientId.trim();
    filters.node = "";
    filters.type = "";
  }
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
  padding: 2px 2px 14px;
  overflow: auto;
}

.workspace-toolbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  margin-bottom: 12px;

  .toolbar-copy {
    display: flex;
    align-items: baseline;
    gap: 10px;
    min-width: 0;
  }

  .toolbar-actions {
    display: flex;
    align-items: center;
    gap: 6px;
    flex: 0 0 auto;
  }

  .refresh-btn {
    width: 30px;
    padding: 0;
  }

  h1 {
    margin: 0;
    font-size: 20px;
    font-weight: 700;
    letter-spacing: -0.01em;
  }

  .sampled-inline {
    color: var(--tio-muted);
    font-size: 12px;
    font-variant-numeric: tabular-nums;
    white-space: nowrap;
  }
}

.overview-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(210px, 1fr));
  gap: 12px;
  margin-bottom: 12px;
}

.overview-card {
  background: var(--tio-surface);
  border: 1px solid var(--tio-border);
  border-radius: var(--tio-radius);
  padding: 12px 14px;
}

.card-label {
  color: var(--tio-muted);
  font-size: 12px;
  margin-bottom: 6px;
}

.card-value {
  color: var(--tio-text-strong);
  font-size: 17px;
  font-weight: 650;
  font-variant-numeric: tabular-nums;
  word-break: break-all;
}

.card-note {
  color: var(--tio-muted);
  font-size: 12px;
  margin-top: 4px;
  line-height: 1.4;
}

.card-note-warn {
  color: var(--tio-warning);
  font-weight: 600;
}

.node-strip {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
  margin-bottom: 14px;
}

.node-pill {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  padding: 6px 12px;
  border: 1px solid var(--tio-border);
  border-radius: var(--tio-radius);
  background: var(--tio-surface);
  color: var(--tio-text);
  font: inherit;
  font-size: 13px;
  line-height: 1.2;
  cursor: pointer;
  transition: border-color 0.15s, background-color 0.15s, color 0.15s;
}

.node-pill:hover {
  border-color: var(--el-color-primary-light-5);
}

.node-pill.is-active {
  border-color: var(--el-color-primary);
  background: var(--el-color-primary-light-9);
  color: var(--el-color-primary);
}

.node-pill-name {
  font-weight: 500;
}

.node-pill-count {
  font-variant-numeric: tabular-nums;
  font-weight: 600;
}

.node-pill-meta {
  font-size: 12px;
  color: var(--el-text-color-secondary);
}

.node-pill.is-active .node-pill-meta {
  color: var(--el-color-primary);
  opacity: 0.75;
}

.node-pill-warn {
  font-size: 11px;
  font-weight: 600;
  color: var(--el-color-warning-dark-2);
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
    margin-bottom: 10px;

    h1 {
      display: none;
    }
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

  .filter-type,
  .filter-client,
  .filter-sort {
    flex: 1;
    width: auto;
    min-width: 140px;
  }
}

@media (max-width: 640px) {
  .workspace-toolbar {
    gap: 10px;
    margin-bottom: 12px;

    h1 {
      font-size: 20px;
    }

    p {
      display: none;
    }
  }

  .toolbar-actions {
    gap: 6px;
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

  .node-strip {
    flex-wrap: nowrap;
    overflow-x: auto;
    -webkit-overflow-scrolling: touch;
    padding-bottom: 4px;
    margin-bottom: 10px;
  }

  .node-pill {
    flex: 0 0 auto;
  }

  .charts {
    gap: 8px;
    margin-bottom: 12px;
  }

  .chart-card {
    padding: 10px 10px 6px;
  }

  .axis-y {
    width: 36px;
    height: 110px;
  }

  .chart {
    height: 110px;
  }

  .table-shell {
    padding: 10px;
  }

  .filters {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 8px;
  }

  .filter-type,
  .filter-client,
  .filter-sort {
    width: 100%;
    min-width: 0;
  }

  .filter-client,
  .filters .el-button {
    grid-column: 1 / -1;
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
    border: 1px solid var(--tio-border);
    border-radius: var(--tio-radius);
    background: var(--tio-surface);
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

  .conn-card-tags {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    flex-shrink: 0;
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
  background: var(--tio-surface);
  border: 1px solid var(--tio-border);
  border-radius: var(--tio-radius);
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
  background: var(--tio-surface);
  border: 1px solid var(--tio-border);
  border-radius: var(--tio-radius);
  padding: 14px;
}

.table-toolbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  margin-bottom: 12px;

  h2 {
    margin: 0;
    font-size: 15px;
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

.filter-type {
  width: 100px;
}

.filter-client {
  width: 220px;
}

.filter-sort {
  width: 200px;
}

.pager {
  display: flex;
  justify-content: flex-end;
  margin-top: 12px;
}

.drawer-quick-link {
  margin-bottom: 10px;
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

.sub-topic {
  cursor: help;
}

.sub-qos {
  display: inline-block;
  margin-left: 8px;
  padding: 0 6px;
  border-radius: 4px;
  background: var(--el-fill-color-light);
  color: var(--el-text-color-secondary);
  font-size: 11px;
  line-height: 18px;
  white-space: nowrap;
}

.internal-subs {
  margin-top: 20px;

  summary {
    cursor: pointer;
    font-size: 13px;
    font-weight: 500;
    color: var(--el-text-color-secondary);
    user-select: none;
  }

  .empty-hint {
    margin: 6px 0 8px;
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
</style>
