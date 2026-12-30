<template>
  <div class="standard-thing-table">
    <el-table
      v-if="!isPhone"
      :data="data"
      scrollbar-always-on
      height="100%"
      size="small"
      style="width: 100%"
      @row-click="viewThing"
    >
      <el-table-column fixed prop="thingId" :label="$t('things.thingId')" :min-width="isPhone ? 140 : 180">
        <template #default="scope">
          <el-button
            link
            type="primary"
            size="small"
            @click.stop.prevent="viewThing(scope.row)"
          >
            {{ scope.row.thingId }}
          </el-button></template
        >
      </el-table-column>
      <el-table-column prop="connected" :label="$t('things.connected')" align="center" :width="isPhone ? 96 : 120">
        <template #default="scope">
          <span :class="['thing-card-status', scope.row.connected ? 'connected' : '']">
            <i></i>
            {{ scope.row.connected ? $t('things.connected') : $t('things.disconnected') }}
          </span>
        </template>
      </el-table-column>
      <el-table-column
        prop="connectedAt"
        :label="$t('things.lastConnectedTime')"
        align="center"
        min-width="180"
      >
        <template #default="scope">{{
          formatTime(scope.row.connectedAt)
        }}</template></el-table-column
      >
      <el-table-column
        prop="remoteAddr"
        :label="$t('things.remoteAddress')"
        align="center"
        min-width="180"
      >
        <template #default="scope">
          {{ scope.row.remoteAddr || "-" }}
        </template>
      </el-table-column>
      <el-table-column prop="createdAt" :label="$t('things.createdAt')" align="center" min-width="180">
        <template #default="scope">{{
          formatTime(scope.row.createdAt)
        }}</template></el-table-column
      >
    </el-table>

    <div v-else class="thing-cards">
      <div
        v-for="(row, index) in data"
        :key="row.thingId || index"
        class="thing-card"
        role="button"
        tabindex="0"
        @click="viewThing(row)"
        @keydown.enter.prevent="viewThing(row)"
        @keydown.space.prevent="viewThing(row)"
      >
        <div class="thing-card-head">
          <span class="thing-card-id">{{ row.thingId || "-" }}</span>
          <span :class="['thing-card-status', row.connected ? 'connected' : '']">
            <i></i>
            {{ row.connected ? $t('things.connected') : $t('things.disconnected') }}
          </span>
        </div>
        <div class="thing-card-meta">
          <span>{{ $t('things.remoteAddress') }} · {{ row.remoteAddr || "-" }}</span>
          <span>{{ $t('things.lastConnectedTime') }} · {{ formatTime(row.connectedAt) }}</span>
        </div>
      </div>
    </div>
  </div>
</template>

<script setup>
import { useRouter } from "vue-router";
import dayjs from "dayjs";
import useThingsAndShadows from "@/reactives/useThingsAndShadows";
import useMediaQuery from "@/reactives/useMediaQuery";

const isPhone = useMediaQuery("(max-width: 640px)");

const formatTime = (time) => {
  return time ? dayjs(time).format("YYYY-MM-DD HH:mm:ss") : "-";
};

const props = defineProps({
  data: Array,
});
const router = useRouter();
const { setCurrentShadow } = useThingsAndShadows();

const viewThing = (thing) => {
  if (thing.thingId) {
    setCurrentShadow({ ...thing, fromList: true });
    router.push(`/things/${thing.thingId}`);
  }
};
</script>

<style scoped lang="scss">
.standard-thing-table {
  width: 100%;
  height: 100%;

  :deep(.el-table__body tr) {
    cursor: pointer;
  }

  :deep(.el-table__body .el-table-fixed-column--left),
  :deep(.el-table__body .el-table-fixed-column--right) {
    background: var(--tio-surface);
  }

  :deep(.el-table__header .el-table-fixed-column--left),
  :deep(.el-table__header .el-table-fixed-column--right) {
    background: var(--tio-surface-soft);
  }

  :deep(.el-table__body tr:hover > td.el-table-fixed-column--left),
  :deep(.el-table__body tr:hover > td.el-table-fixed-column--right) {
    background: var(--tio-accent-soft);
  }

  .thing-cards {
    display: flex;
    flex-direction: column;
    gap: 8px;
    padding: 10px;
  }

  .thing-card {
    display: flex;
    flex-direction: column;
    gap: 8px;
    width: 100%;
    padding: 10px;
    border: 1px solid var(--tio-border);
    border-radius: var(--tio-radius);
    background: var(--tio-bg-elevated);
    color: var(--tio-text);
    text-align: left;
    cursor: pointer;

    &:active {
      background: var(--tio-surface-soft);
    }
  }

  .thing-card-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
  }

  .thing-card-id {
    min-width: 0;
    color: var(--tio-link);
    font-size: 14px;
    font-weight: 650;
    word-break: break-all;
  }

  .thing-card-status {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    flex: 0 0 auto;
    height: 22px;
    padding: 0 8px;
    border: 1px solid var(--tio-border);
    border-radius: 999px;
    color: var(--tio-muted);
    background: var(--tio-surface-soft);
    font-size: 11px;
    font-weight: 650;
    white-space: nowrap;

    i {
      width: 6px;
      height: 6px;
      border-radius: 50%;
      background: var(--tio-muted);
    }

    &.connected {
      border-color: rgba(34, 197, 94, 0.26);
      color: var(--tio-success);
      background: var(--tio-success-soft);

      i {
        background: var(--tio-success);
      }
    }
  }

  .thing-card-meta {
    display: flex;
    flex-direction: column;
    gap: 3px;
    color: var(--tio-muted);
    font-size: 12px;
    word-break: break-all;
  }
}
</style>
