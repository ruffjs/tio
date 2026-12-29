<template>
  <div class="standard-thing-table">
    <el-table
      v-if="!isPhone"
      :data="data"
      scrollbar-always-on
      height="100%"
      size="small"
      style="width: 100%"
    >
      <el-table-column fixed prop="thingId" :label="$t('things.thingId')" :min-width="isPhone ? 140 : 180">
        <template #default="scope">
          <el-button
            link
            type="primary"
            size="small"
            @click.prevent="viewThing(scope.row)"
          >
            {{ scope.row.thingId }}
          </el-button></template
        >
      </el-table-column>
      <el-table-column prop="connected" :label="$t('things.connected')" align="center" :width="isPhone ? 96 : 120">
        <template #default="scope">
          <el-button
            v-if="scope.row.connected"
            type="success"
            size="small"
            icon="CircleCheckFilled"
            plain
            round
            >True</el-button
          >
          <el-button v-else type="info" size="small" icon="Warning" plain round
            >False</el-button
          >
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
      <el-table-column :fixed="isPhone ? false : 'right'" :label="$t('things.operations')" align="center" :min-width="isPhone ? 120 : 180">
        <template #default="scope">
          <el-button
            link
            type="primary"
            size="small"
            :disabled="scope.row.thingId === void 0"
            @click.prevent="viewObject(scope.row, 'Raw Data', true)"
          >
            {{ $t("things.viewShadow") }}
          </el-button>
          <DeleteButton
            title="Are you sure to delete this Thing?"
            :disabled="scope.row.thingId === void 0"
            @confirm="deleteThing(scope.row)"
          />
        </template>
      </el-table-column>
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
        <div class="thing-card-actions" @click.stop>
          <el-button
            link
            type="primary"
            size="small"
            :disabled="row.thingId === void 0"
            @click.prevent="viewObject(row, 'Raw Data', true)"
          >
            {{ $t("things.viewShadow") }}
          </el-button>
          <DeleteButton
            title="Are you sure to delete this Thing?"
            :disabled="row.thingId === void 0"
            @confirm="deleteThing(row)"
          />
        </div>
      </div>
    </div>
  </div>
  <ObjectViewer
    :visible="!!objectToBeView"
    :data="objectToBeView"
    :type="titleOfViewer"
    :as-tree="viewObjectAsTree"
    @close="handleCloseViewer"
  />
</template>

<script setup>
import { computed, ref } from "vue";
import { useRouter } from "vue-router";
import dayjs from "dayjs";
import useThingsAndShadows from "@/reactives/useThingsAndShadows";
import ObjectViewer from "@/components/common/ObjectViewer.vue";
import DeleteButton from "./DeleteButton.vue";
import useObjectViewer from "@/reactives/useObjectViewer";
import { diffState } from "@/utils/shadow";
import useMqtt from "@/reactives/useMqtt";
import useMediaQuery from "@/reactives/useMediaQuery";
import { notifyDone } from "@/utils/layout";

const isPhone = useMediaQuery("(max-width: 640px)");

const formatTime = (time) => {
  return time ? dayjs(time).format("YYYY-MM-DD HH:mm:ss") : "-";
};

const isSolved = (thing) => {
  const { desired, reported } = thing.state || {};
  return JSON.stringify(desired) === JSON.stringify(reported);
};

const props = defineProps({
  data: Array,
});
const router = useRouter();
const { setCurrentShadow, delThing } = useThingsAndShadows();
const { removeConnectionsByClientId } = useMqtt();
const {
  objectToBeView,
  titleOfViewer,
  viewObjectAsTree,
  viewObject,
  handleCloseViewer,
} = useObjectViewer();

const viewThing = (thing) => {
  if (thing.thingId) {
    setCurrentShadow({ ...thing, fromList: true });
    router.push(`/things/${thing.thingId}`);
  }
};

const deleteThing = (thing) => {
  if (thing.thingId) {
    delThing(thing.thingId).then((ok) => {
      if (ok) {
        // console.log("deleted", thing.thingId);
        removeConnectionsByClientId(thing.thingId);
        notifyDone(`Delete ${thing.thingId}`);
      }
    });
  }
};
</script>

<style scoped lang="scss">
.standard-thing-table {
  width: 100%;
  height: 100%;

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

  .thing-card-actions {
    display: flex;
    align-items: center;
    justify-content: flex-end;
    gap: 12px;
    padding-top: 6px;
    border-top: 1px solid var(--tio-border);
  }
}
</style>
