<template>
  <div class="main-view">
    <div class="thing-detail" :style="{ height: route.params.thingId ? '100%' : '0%' }">
      <router-view></router-view>
    </div>
    <div v-show="showList" class="thing-list" :class="{ active }" v-loading="querying">
      <header class="workspace-toolbar">
        <div class="toolbar-copy">
          <h1>{{ $t('things.navTitle') }}</h1>
        </div>
        <div class="toolbar-actions">
          <el-button type="primary" icon="Plus" @click="isAdding = true">
            {{ $t('nav.addThing') }}
          </el-button>
        </div>
      </header>

      <!-- 简易筛选栏 -->
      <div v-if="queryMode === 'simple'" class="simple-search-bar">
        <el-input
          v-model="keyword"
          class="simple-keyword"
          :placeholder="$t('things.searchPlaceholder')"
          clearable
          prefix-icon="Search"
          @keyup.enter="handleSimpleSearch"
          @clear="handleSimpleSearch"
        />
        <el-select
          v-model="statusFilter"
          class="simple-status"
          @change="handleSimpleSearch"
        >
          <el-option value="all" :label="$t('things.allStatus')" />
          <el-option value="connected" :label="$t('things.connected')" />
          <el-option value="disconnected" :label="$t('things.disconnected')" />
        </el-select>
        <el-button
          icon="Refresh"
          :loading="querying"
          :title="$t('common.refresh')"
          :aria-label="$t('common.refresh')"
          class="simple-refresh"
          @click="refresh"
        />
        <el-button class="mode-switch" @click="enterSqlMode">
          {{ $t('things.sqlMode') }}
        </el-button>
      </div>

      <!-- SQL 高级查询 -->
      <div v-else class="list-view-search">
        <div class="list-view-search-left">
          <div class="list-view-query-editor">
            <SQLEditor v-model="query" v-model:focused="focused" ref="sqlEditor" @submit="handleSearch" />
            <div class="list-view-query-link">
              <el-tooltip :content="$t('things.queryTips')" placement="top">
                <el-button icon="Link" size="small" circle @click="handleOpenDoc" />
              </el-tooltip>
            </div>
          </div>
        </div>
        <div class="list-view-search-right">
          <el-button type="primary" @click="handleSearch" :title="$t('things.queryShortcut')" :loading="querying" icon="Search">
            {{ $t('things.query') }}
          </el-button>
          <el-button v-if="queryHistory.length > 0" @click="showHistory = !showHistory" text size="small" type="primary" icon="Clock" :title="$t('common.history')" />
          <el-button class="mode-switch" @click="enterSimpleMode">
            {{ $t('things.simpleMode') }}
          </el-button>
        </div>
      </div>

      <!-- 查询历史 -->
      <div v-if="showHistory && queryMode === 'sql'" class="list-view-active-body">
        <div class="query-history" @click="showHistory = false">
          <div class="query-history-header">
            <h4>{{ $t('common.history') }}</h4>
            <div class="query-history-actions">
              <el-button text @click.stop="clearQueryHistory" size="small">
                <el-icon><Delete /></el-icon>
                {{ $t('common.clear') }}
              </el-button>
              <el-button text @click="showHistory = false">
                <el-icon><Close /></el-icon>
              </el-button>
            </div>
          </div>
          <div class="query-history-content">
            <div
              v-for="(historyQuery, index) in queryHistory"
              :key="index"
              class="query-history-item"
              role="button"
              tabindex="0"
              @keydown.enter.prevent="selectFromHistory(historyQuery)"
              @keydown.space.prevent="selectFromHistory(historyQuery)"
              @click.stop="selectFromHistory(historyQuery)"
            >
              <div class="query-history-item-content">{{ historyQuery }}</div>
            </div>
            <div v-if="queryHistory.length === 0" class="query-history-empty">
              <el-text type="info">{{ $t('common.noHistory') }}</el-text>
            </div>
          </div>
        </div>
      </div>

      <!-- 主要内容区域 -->
      <div v-if="active && !showHistory" class="list-view-active-body">
        <!-- SQL 模板建议 -->
        <div v-if="focused && queryMode === 'sql'" class="sql-editor-tpls" @click="focused = false">
          <div class="sql-editor-tpls-header">
            <h4>{{ $t('common.example') }}</h4>
            <el-button text @click="focused = false">
              <el-icon><Close /></el-icon>
            </el-button>
          </div>
          <div class="sql-editor-tpls-content">
            <div
              v-for="(suggestion, index) in suggestions"
              :key="index"
              class="sql-editor-tpl-item"
              role="button"
              tabindex="0"
              @keydown.enter.prevent="handleSelect(suggestion)"
              @keydown.space.prevent="handleSelect(suggestion)"
              @click.stop="handleSelect(suggestion)"
            >
              <div class="sql-editor-tpl-item-header">
                <el-tag size="small" type="primary">{{ $t(suggestion.label) }}</el-tag>
                <el-tag v-if="suggestion.autoTrigger" size="small" type="success">{{ $t('things.auto') }}</el-tag>
              </div>
              <div class="sql-editor-tpl-item-content">{{ suggestion.value }}</div>
            </div>
          </div>
        </div>

        <!-- 数据列表 -->
        <div v-else-if="total > 0" class="list-view-things">
          <ThingsList
            :items="list"
            :page-index="params.pageIndex"
            :page-size="params.pageSize"
            :total="total"
            :isStandard="isSelectAll"
            @page-index-change="handlePageIndexChange"
            @page-size-change="handlePageSizeChange"
          />
        </div>

        <!-- 空状态 -->
        <div v-else-if="empty" class="list-view-empty">
          <el-empty :image-size="120" :description="$t('things.noResults')">
            <el-button type="primary" @click="handleClear">
              {{ $t('common.reset') }}
            </el-button>
          </el-empty>
        </div>
      </div>

      <!-- 错误 / 初始状态 -->
      <div v-else-if="!showHistory && error" class="list-view-inactive-body">
        <div class="list-view-error">
          <div class="list-view-error-header">
            <el-text type="danger">
              <el-icon><Warning /></el-icon>
              {{ $t('common.error') }}
            </el-text>
            <el-button text @click="error = ''">
              <el-icon><Close /></el-icon>
            </el-button>
          </div>
          <div class="list-view-error-content">
            <JSONEditor mode="tree" :model-value="error" read-only />
          </div>
        </div>
      </div>
    </div>
  </div>
  <AddThingForm v-if="isAdding" @close="isAdding = false" />
</template>

<script setup>
import { ref, reactive, watch, computed, defineAsyncComponent, onMounted, onUnmounted, nextTick } from "vue";
import { useRoute } from "vue-router";
import { suggestions } from "@/configs/query";
import { queryShadows } from "@/apis";
import { TSCE_MQTO, TSCE_MQTT } from "@/utils/event";
import SQLEditor from "@/components/list/SQLEditor.vue";
import JSONEditor from "@/components/common/JSONEditor.vue";
import useThingsAndShadows from "@/reactives/useThingsAndShadows";
import useThingEvent from "@/reactives/useThingEvent";

defineOptions({
  name: "List",
  inheritAttrs: false,
});

const ThingsList = defineAsyncComponent(() => import("@/components/list/ThingsList.vue"));
const AddThingForm = defineAsyncComponent(() => import("@/components/layout/AddThingForm.vue"));

const defaultPageSize = 20;
const defaultOrderSql = "SELECT * FROM shadow ORDER BY updatedAt DESC";

const sqlEditor = ref();
const route = useRoute();
const { shadowListUpdateTag } = useThingsAndShadows();
const { onSomethingStatusChange } = useThingEvent();

const queryMode = ref("simple");
const keyword = ref("");
const statusFilter = ref("all");
const isAdding = ref(false);

const query = ref(defaultOrderSql);
const querying = ref(false);
const isSelectAll = ref(true);
const list = ref([]);
const total = ref(0);
const focused = ref(false);
const empty = ref(false);
const error = ref("");
const showHistory = ref(false);
const queryHistory = ref([]);
const active = computed(() => focused.value || total.value > 0 || empty.value);
const showList = computed(() => !route.path.includes("/things/"));

const params = reactive({
  pageIndex: 1,
  pageSize: defaultPageSize,
  query: defaultOrderSql,
});

const buildSimpleSql = () => {
  const conds = [];
  const kw = keyword.value.trim();
  if (kw) {
    conds.push(`thingId LIKE '%${kw.replaceAll("'", "''")}%'`);
  }
  if (statusFilter.value === "connected") {
    conds.push("connected = true");
  } else if (statusFilter.value === "disconnected") {
    conds.push("(connected = false OR connected IS NULL)");
  }
  const where = conds.length ? ` WHERE ${conds.join(" AND ")}` : "";
  return `SELECT * FROM shadow${where} ORDER BY updatedAt DESC`;
};

const reset = () => {
  focused.value = false;
  list.value = [];
  total.value = 0;
  empty.value = false;
  error.value = "";
};

const handleOpenDoc = () => window.open("/docs/#/shadows/query", "_blank");

const enterSqlMode = () => {
  showHistory.value = false;
  query.value = buildSimpleSql();
  queryMode.value = "sql";
};

const enterSimpleMode = () => {
  focused.value = false;
  showHistory.value = false;
  queryMode.value = "simple";
  handleSimpleSearch();
};

const handleSimpleSearch = () => {
  showHistory.value = false;
  const sql = buildSimpleSql();
  query.value = sql;
  params.query = sql;
  params.pageIndex = 1;
  fetchList(false);
};

const handleClear = () => {
  if (queryMode.value === "simple") {
    keyword.value = "";
    statusFilter.value = "all";
    handleSimpleSearch();
    return;
  }
  query.value = defaultOrderSql;
  handleSearch(false);
};

const handleSelect = async (suggestion) => {
  query.value = suggestion.value;
  if (suggestion.autoTrigger) {
    await nextTick();
    handleSearch();
  } else if (total.value > 0) {
    focused.value = false;
  }
};

const handleSearch = (syncSql = true) => {
  showHistory.value = false;
  if (syncSql) {
    sqlEditor.value?.syncValueTrim();
  }
  const value = query.value?.trim() || defaultOrderSql;
  query.value = value;
  params.query = value;
  params.pageIndex = 1;
  fetchList(true);
};

const handleKeydown = (event) => {
  if (queryMode.value === "sql" && (event.metaKey || event.ctrlKey) && event.key === "Enter") {
    event.preventDefault();
    handleSearch();
  } else if (event.key === "Escape") {
    if (focused.value) {
      focused.value = false;
    } else if (error.value) {
      error.value = "";
    }
  }
};

const loadQueryHistory = () => {
  try {
    const history = JSON.parse(localStorage.getItem("queryHistory") || "[]");
    queryHistory.value = Array.isArray(history) ? history : [];
  } catch (err) {
    console.warn("Failed to load query history:", err);
    queryHistory.value = [];
  }
};

const clearQueryHistory = () => {
  localStorage.removeItem("queryHistory");
  queryHistory.value = [];
};

const selectFromHistory = (historyQuery) => {
  query.value = historyQuery;
  showHistory.value = false;
  handleSearch(false);
};

onMounted(() => {
  document.addEventListener("keydown", handleKeydown);
  loadQueryHistory();
  if (showList.value) {
    handleSimpleSearch();
  }
});

onUnmounted(() => {
  document.removeEventListener("keydown", handleKeydown);
});

const handlePageIndexChange = (value) => {
  params.pageIndex = value;
  fetchList(false);
};

const handlePageSizeChange = (value) => {
  params.pageIndex = 1;
  params.pageSize = value;
  fetchList(false);
};

const fetchList = async (recordHistory = false) => {
  try {
    querying.value = true;
    isSelectAll.value = params.query.toLowerCase().startsWith("select *");
    const { data } = await queryShadows(params);
    reset();
    list.value = data.content;
    total.value = data.total;
    empty.value = data.total === 0;

    if (recordHistory && params.query && params.query !== suggestions[0].value) {
      const q = JSON.parse(localStorage.getItem("queryHistory") || "[]");
      const newHistory = [params.query, ...q.filter((item) => item !== params.query)].slice(0, 10);
      queryHistory.value = newHistory;
      localStorage.setItem("queryHistory", JSON.stringify(newHistory));
    }
  } catch (err) {
    reset();
    console.error("Query failed:", err);
    error.value = JSON.stringify(
      {
        code: err?.code,
        message: err?.message || String(err || "Query failed"),
      },
      null,
      2
    );
  } finally {
    querying.value = false;
  }
};

const refresh = () => {
  fetchList(false);
};

watch(shadowListUpdateTag, () => {
  if (total.value || empty.value) refresh();
});
watch(showList, (visible) => {
  if (visible && !total.value && !empty.value && !querying.value) {
    handleSimpleSearch();
  }
});
onSomethingStatusChange(({ thingId: eventThingId, type }) => {
  const shadow = list.value.find(({ thingId }) => thingId === eventThingId);
  if (shadow && (type === TSCE_MQTT || type === TSCE_MQTO)) {
    refresh();
  }
});
</script>

<style scoped lang="scss">
.main-view {
  width: 100%;
  padding: 0;
  overflow: hidden;
  color: var(--tio-text);

  .thing-detail {
    width: 100%;
    height: auto;
    border-radius: var(--tio-radius);
    background: transparent;
  }

  .thing-list {
    display: flex;
    flex-direction: column;
    align-items: stretch;
    min-width: 0;
    padding: 2px 2px 14px;
  }

  .workspace-toolbar {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    margin-bottom: 12px;

    .toolbar-copy {
      min-width: 0;

      h1 {
        margin: 0;
        font-size: 20px;
        font-weight: 700;
        letter-spacing: -0.01em;
      }
    }

    .toolbar-actions {
      display: flex;
      align-items: center;
      gap: 8px;
      flex: 0 0 auto;

      .el-button + .el-button {
        margin-left: 0;
      }
    }
  }

  .simple-search-bar {
    display: flex;
    align-items: center;
    gap: 8px;
    width: 100%;

    .simple-keyword {
      flex: 1;
      min-width: 0;
    }

    .simple-status {
      width: 140px;
      flex: 0 0 auto;
    }

    .simple-refresh {
      width: 32px;
      padding: 0;
      flex: 0 0 auto;
    }

    .el-button + .el-button {
      margin-left: 0;
    }

    .mode-switch {
      color: var(--tio-muted);
    }
  }

  .list-view-search,
  .list-view-things,
  .sql-editor-tpls,
  .query-history,
  .list-view-empty,
  .list-view-error {
    border: 1px solid var(--tio-border);
    background: var(--tio-surface);
    color: var(--tio-text);
    box-shadow: none;
  }

  .list-view-search {
    position: relative;
    display: flex;
    width: 100%;
    height: 70px;
    padding: 0;
    border-radius: var(--tio-radius);
    overflow: hidden;

    .list-view-search-left {
      flex: 1;
      width: 0;
      padding: 8px 0 8px 8px;

      .list-view-query-editor {
        position: relative;
        width: 100%;
        height: 100%;
        white-space: nowrap;
        overflow: hidden;
        border: 1px solid var(--tio-border);
        border-radius: var(--tio-radius);
        background: var(--tio-surface);
        transition: border-color 0.18s ease;

        &:focus-within {
          border-color: var(--tio-accent-strong);
        }

        .list-view-query-link {
          position: absolute;
          top: 12px;
          right: 8px;
          z-index: 10;
        }
      }
    }

    .list-view-search-right {
      display: flex;
      flex-direction: row;
      justify-content: flex-end;
      align-items: center;
      gap: 8px;
      flex: 0 0 auto;
      height: 70px;
      padding: 8px 12px;

      .el-button {
        height: 36px;
        margin: 0;
        font-size: 13px;
        font-weight: 650;
        white-space: nowrap;

        &.el-button--text,
        &.is-text {
          width: 32px;
          height: 32px;
          padding: 0;
          color: var(--tio-muted);

          &:hover,
          &:focus-visible {
            background: var(--tio-accent-soft);
            color: var(--tio-text-strong);
          }
        }
      }
    }
  }

  .list-view-active-body {
    flex: 1;
    width: 100%;
    min-height: 360px;
    margin-top: 14px;

    .list-view-things {
      width: 100%;
      height: calc(100vh - 196px);
      min-height: 360px;
      overflow: hidden;
      border-radius: var(--tio-radius);
    }

    .sql-editor-tpls {
      width: 100%;
      height: calc(100vh - 196px);
      min-height: 360px;
      overflow: hidden;
      border-radius: var(--tio-radius);

      .sql-editor-tpls-header {
        display: flex;
        justify-content: space-between;
        align-items: center;
        padding: 14px 16px;
        border-bottom: 1px solid var(--tio-border);
        background: var(--tio-surface-soft);

        h4 {
          margin: 0;
          color: var(--tio-text-strong);
          font-size: 15px;
          font-weight: 650;
        }
      }

      .sql-editor-tpls-content {
        height: calc(100% - 56px);
        padding: 12px;
        overflow-y: auto;

        .sql-editor-tpl-item {
          margin-bottom: 8px;
          padding: 10px 12px;
          border: 1px solid var(--tio-border);
          border-radius: var(--tio-radius);
          background: var(--tio-surface-soft);
          cursor: pointer;

          &:hover,
          &:focus-visible {
            border-color: var(--tio-accent-strong);
            background: var(--tio-accent-soft);
          }

          .sql-editor-tpl-item-header {
            display: flex;
            gap: 8px;
            margin-bottom: 4px;
          }

          .sql-editor-tpl-item-content {
            color: var(--tio-text);
            font-family: var(--tio-mono);
            font-size: 12px;
            line-height: 1.4;
            word-break: break-all;
          }
        }
      }
    }

    .query-history {
      width: 100%;
      height: 400px;
      overflow: hidden;
      border-radius: var(--tio-radius);

      .query-history-header {
        display: flex;
        justify-content: space-between;
        align-items: center;
        padding: 14px 16px;
        border-bottom: 1px solid var(--tio-border);
        background: var(--tio-surface-soft);

        h4 {
          margin: 0;
          color: var(--tio-text-strong);
          font-size: 15px;
          font-weight: 650;
        }

        .query-history-actions {
          display: flex;
          gap: 8px;
        }
      }

      .query-history-content {
        height: calc(100% - 56px);
        padding: 16px;
        overflow-y: auto;

        .query-history-item {
          margin-bottom: 8px;
          padding: 12px;
          border: 1px solid var(--tio-border);
          border-radius: var(--tio-radius);
          background: var(--tio-surface-soft);
          cursor: pointer;

          &:hover,
          &:focus-visible {
            border-color: var(--tio-accent-strong);
            background: var(--tio-accent-soft);
          }

          .query-history-item-content {
            color: var(--tio-text);
            font-family: var(--tio-mono);
            font-size: 13px;
            line-height: 1.4;
            word-break: break-all;
          }
        }

        .query-history-empty {
          display: flex;
          align-items: center;
          justify-content: center;
          height: 100px;
          color: var(--tio-muted);
        }
      }
    }

    .list-view-empty {
      display: flex;
      align-items: center;
      justify-content: center;
      width: 100%;
      height: 320px;
      border-radius: var(--tio-radius);
    }
  }

  .list-view-inactive-body {
    width: 100%;
    height: 260px;
    margin-top: 14px;

    .list-view-error {
      width: 100%;
      height: 100%;
      overflow: hidden;
      border-color: rgba(239, 68, 68, 0.24);
      border-radius: var(--tio-radius);

      .list-view-error-header {
        display: flex;
        justify-content: space-between;
        align-items: center;
        padding: 12px 16px;
        border-bottom: 1px solid rgba(239, 68, 68, 0.24);
        background: var(--tio-danger-soft);

        .el-text {
          display: flex;
          align-items: center;
          gap: 8px;
          font-weight: 650;
        }
      }

      .list-view-error-content {
        height: calc(100% - 50px);
        padding: 16px;
      }
    }
  }

  :deep(.sql-edit-container .cm-editor) {
    height: 100%;
    line-height: 1.5;
    direction: ltr;
    font-size: 14px;

    .cm-scroller {
      width: 100%;
      height: 100%;
      padding: 8px;
    }

    .cm-content {
      padding: 0;
    }
  }

  :deep(.jse-main) {
    position: relative;
    height: 100%;
    border-radius: var(--tio-radius);
  }
}

@media (max-width: 900px) {
  .main-view {
    .workspace-toolbar {
      margin-bottom: 10px;

      .toolbar-copy {
        display: none;
      }

      .toolbar-actions {
        width: 100%;
        justify-content: flex-end;
      }
    }
  }
}

@media (max-width: 640px) {
  .main-view {
    .thing-list {
      padding: 0;
    }

    .workspace-toolbar {
      margin-bottom: 10px;

      .toolbar-actions .el-button {
        width: 100%;
      }
    }

    .simple-search-bar {
      display: grid;
      grid-template-columns: minmax(0, 1fr) auto auto;
      gap: 8px;

      .simple-keyword {
        grid-column: 1 / -1;
      }

      .simple-status {
        width: 100%;
      }
    }

    .list-view-search {
      flex-direction: column;
      gap: 8px;
      height: auto;
      padding: 10px;

      .list-view-search-left {
        flex: none;
        width: 100%;
        padding: 0;

        .list-view-query-editor {
          height: 48px;
        }

        .list-view-query-link {
          display: none;
        }
      }

      .list-view-search-right {
        flex: none;
        width: 100%;
        height: auto;
        justify-content: stretch;
        padding: 0;

        .el-button {
          flex: 1;
          height: 40px;
        }

        .el-button.el-button--text,
        .el-button.is-text {
          flex: 0 0 40px;
          width: 40px;
          height: 40px;
        }
      }
    }

    .list-view-active-body {
      min-height: 0;
      margin-top: 12px;

      .list-view-things {
        height: auto;
        min-height: 0;
        overflow: visible;
      }

      .list-view-empty {
        height: 240px;
      }

      .sql-editor-tpls,
      .query-history {
        position: fixed;
        inset: 0;
        z-index: 30;
        width: auto;
        height: 100dvh;
        min-height: 0;
        margin: 0;
        padding-top: env(safe-area-inset-top);
        border-radius: 0;
      }
    }
  }
}
</style>
