<template>
  <div class="thing-view">
    <div class="thing-summary">
      <template v-if="!isPhone">
        <div class="thing-summary-main">
          <el-tooltip :content="$t('things.backToList')" placement="bottom">
            <el-button class="thing-back-button" link circle icon="Back" @click="handleBack2List" />
          </el-tooltip>
          <div class="thing-title-group">
            <div class="thing-title-row">
              <h2>{{ thingId }}</h2>
              <span :class="['thing-status-pill', shadow?.connected ? 'connected' : '']">
                <i></i>
                {{ shadow?.connected ? $t('things.connected') : $t('things.disconnected') }}
              </span>
            </div>
            <div class="thing-meta-strip">
              <span v-if="thing.remoteAddr" class="thing-meta-chip">
                <el-icon>
                  <Location />
                </el-icon>
                {{ thing.remoteAddr }}
              </span>
              <span v-if="thing.version" class="thing-meta-chip">
                <el-icon>
                  <Document />
                </el-icon>
                {{ $t('things.version') }}: {{ thing.version }}
              </span>
            </div>
          </div>
        </div>
        <div class="thing-summary-actions">
          <el-tooltip v-if="shadow?.connected" :content="$t('things.viewInBroker')">
            <el-button icon="Connection" plain circle :aria-label="$t('things.viewInBroker')"
              @click="viewInBroker" />
          </el-tooltip>
          <el-tooltip :content="$t('things.editThing')">
            <el-button icon="Edit" plain circle @click="editVisible = true" />
          </el-tooltip>
          <el-tooltip :content="$t('nav.kickOut')">
            <el-button v-if="shadow?.connected" type="danger" plain circle icon="RemoveFilled"
              @click="handleKickOutSelected" />
          </el-tooltip>
          <el-tooltip :content="$t('things.reloadData')">
            <el-button icon="RefreshRight" plain circle @click="refreshThingData" />
          </el-tooltip>
        </div>
      </template>
      <template v-else>
        <div class="thing-summary-bar">
          <div class="thing-summary-bar-left">
            <el-button class="thing-back-button" link circle icon="Back" @click="handleBack2List" />
            <h2 class="thing-mobile-id">{{ thingId }}</h2>
            <span :class="['thing-status-pill', shadow?.connected ? 'connected' : '']">
              <i></i>
              {{ shadow?.connected ? $t('things.connected') : $t('things.disconnected') }}
            </span>
          </div>
          <div class="thing-summary-actions">
            <el-button v-if="shadow?.connected" icon="Connection" plain circle
              :aria-label="$t('things.viewInBroker')" @click="viewInBroker" />
            <el-button icon="Edit" plain circle :aria-label="$t('things.editThing')" @click="editVisible = true" />
            <el-button v-if="shadow?.connected" type="danger" plain circle icon="RemoveFilled"
              :aria-label="$t('nav.kickOut')" @click="handleKickOutSelected" />
            <el-button icon="RefreshRight" plain circle :aria-label="$t('things.reloadData')"
              @click="refreshThingData" />
          </div>
        </div>
        <div v-if="thing.remoteAddr || thing.version" class="thing-meta-strip">
          <span v-if="thing.remoteAddr" class="thing-meta-chip">
            <el-icon><Location /></el-icon>
            {{ thing.remoteAddr }}
          </span>
          <span v-if="thing.version" class="thing-meta-chip">
            <el-icon><Document /></el-icon>
            {{ $t('things.version') }}: {{ thing.version }}
          </span>
        </div>
      </template>
    </div>

    <div class="thing-workspace">
      <aside class="thing-sidebar">
        <section class="thing-side-section">
          <button
            v-if="isMobile"
            type="button"
            class="thing-side-toggle"
            :aria-expanded="basicInfoOpen"
            @click="basicInfoOpen = !basicInfoOpen"
          >
            <span>{{ $t('things.basicInfo') }}</span>
            <el-icon>
              <ArrowDown v-if="basicInfoOpen" />
              <ArrowRight v-else />
            </el-icon>
          </button>
          <h3 v-else>{{ $t('things.basicInfo') }}</h3>
          <KeyValueDisplayer v-if="!isMobile || basicInfoOpen" :data="metaData" :fields="metaFields" />
        </section>

        <section class="thing-side-section">
          <h3 v-if="!isMobile">{{ $t('things.actions') }}</h3>
          <div class="thing-action-stack">
            <el-button icon="TopRight" @click="invokeVisible = true" block>
              {{ $t('things.requestDirectMethod') }}
            </el-button>
            <MqttClients v-if="!isMobile" />
          </div>
        </section>
      </aside>

      <main class="thing-shadow-panel">
        <ShadowTags
          :data="shadow?.tags"
          @add="openAddTags"
          @edit="openEditTag"
          @delete="handleDeleteTag"
        />
        <div class="thing-shadow-state">
          <ShadowData @call="openDesiredDialog" />
        </div>
      </main>
    </div>
  </div>
  <InvokeMethodDialog
    v-if="invokeVisible"
    :visible="invokeVisible"
    :thing-id="thingId"
    @done="updateCurrentShadow"
    @close="invokeVisible = false"
  />
  <SetTagsDialog
    v-if="tagsVisible"
    :visible="tagsVisible"
    :thing-id="thingId"
    :initial-tag="editingTag"
    @done="updateCurrentShadow"
    @close="closeTagsDialog"
  />
  <SetDesiredDialog
    v-if="desiredVisible"
    :visible="desiredVisible"
    :thing-id="thingId"
    :current-desired="shadow?.state?.desired"
    :initial-desired="desiredInitial"
    :current-reported="shadow?.state?.reported"
    :current-version="shadow?.version || 0"
    @done="updateCurrentShadow"
    @close="closeDesiredDialog"
  />
  <EditThingForm v-if="editVisible" :visible="editVisible" :model="thing" @close="editVisible = false" @save="handleSaveThing" />
</template>

<script setup>
import { computed, defineAsyncComponent, nextTick, onMounted, reactive, ref } from "vue";
import { ElMessage, ElMessageBox } from "element-plus";
import { useRouter } from "vue-router";
import { useI18n } from "vue-i18n";
import { getThing, kickOutClient, patchThing, setShadowTags } from "@/apis";
import useThingsAndShadows from "@/reactives/useThingsAndShadows";
import useMediaQuery from "@/reactives/useMediaQuery";
import { createMetaFields } from "@/configs/thing";
import KeyValueDisplayer from "@/components/common/KeyValueDisplayer.vue";
import ShadowTags from "@/components/thing/ShadowTags.vue";
import ShadowData from "@/components/thing/ShadowData.vue";
import MqttClients from "@/components/thing/MqttClientsOfThing.vue";
import {
  TSCE_MQTO,
  TSCE_MQTT,
  TSCE_MSGO,
  TSCE_MSGI,
} from "@/utils/event";
import useThingEvent from "@/reactives/useThingEvent";

defineOptions({
  name: "Thing",
  inheritAttrs: false,
});

const InvokeMethodDialog = defineAsyncComponent(() => import("@/components/thing/InvokeMethodDialog.vue"));
const SetTagsDialog = defineAsyncComponent(() => import("@/components/thing/SetTagsDialog.vue"));
const SetDesiredDialog = defineAsyncComponent(() => import("@/components/thing/SetDesiredDialog.vue"));
const EditThingForm = defineAsyncComponent(() => import("@/components/thing/EditThingForm.vue"));

const router = useRouter();
const { t } = useI18n();
const isMobile = useMediaQuery("(max-width: 900px)");
const isPhone = useMediaQuery("(max-width: 640px)");
const basicInfoOpen = ref(false);
const {
  route,
  selectedThingId: thingId,
  currentShadow: shadow,
  setCurrentShadow,
  updateCurrentShadow,
  updateThings,
} = useThingsAndShadows();
const { onSomethingStatusChange } = useThingEvent();
const isFromList = ref(false);
const thing = reactive({});
const invokeVisible = ref(false);
const tagsVisible = ref(false);
const editingTag = ref(null);
const desiredVisible = ref(false);
const desiredInitial = ref(null);
const editVisible = ref(false);
const metaFields = computed(() => createMetaFields(t));
// 设备级协议/编码为空时跟随部署配置
const metaData = computed(() => ({
  ...thing,
  messageProtocol: thing.messageProtocol || t("things.followDeployDefault"),
  payloadEncoding: thing.payloadEncoding || t("things.followDeployDefault"),
}));

const openAddTags = () => {
  editingTag.value = null;
  tagsVisible.value = true;
};

const openEditTag = (tag) => {
  editingTag.value = tag;
  tagsVisible.value = true;
};

const closeTagsDialog = () => {
  tagsVisible.value = false;
  editingTag.value = null;
};

const openDesiredDialog = (initial = null) => {
  desiredInitial.value = initial && typeof initial === "object" ? initial : null;
  desiredVisible.value = true;
};

const closeDesiredDialog = () => {
  desiredVisible.value = false;
  desiredInitial.value = null;
};

const handleDeleteTag = async (key) => {
  try {
    await setShadowTags(thingId.value, { [key]: null });
    await updateCurrentShadow();
    ElMessage.success(t("common.success"));
  } catch (error) {
    console.error("delete tag failed", error);
  }
};

const handleBack2List = () => {
  if (isFromList.value) {
    router.back();
  } else {
    router.replace("/");
  }
  setCurrentShadow(null);
};

const refreshThingData = async () => {
  await Promise.all([
    getBasicInfo(),
    updateCurrentShadow()
  ]);
  ElMessage.success(t('common.success'));
};

const getBasicInfo = async () => {
  try {
    const res = await getThing(thingId.value);
    // console.log("getBasicInfo", res);
    Object.assign(thing, res.data);
  } catch (error) {
    console.error("error", error);
  }
};

const handleSaveThing = async (payload) => {
  try {
    await patchThing(thingId.value, payload);
    editVisible.value = false;
    await updateThings();
    await getBasicInfo();
    ElMessage.success(t("common.success"));
  } catch (error) {
    console.error("error", error);
    ElMessage.error(t("common.error"));
  }
};

onSomethingStatusChange(async ({ thingId: eventThingId, type, about }) => {
  // console.log(eventThingId, type, about);
  if (eventThingId === thingId.value) {
    console.log(type, about);
    switch (type) {
      case TSCE_MQTT:
      case TSCE_MQTO:
      case TSCE_MSGO:
      case TSCE_MSGI:
        updateCurrentShadow();
        break;

      default:
        break;
    }
  } else if (eventThingId === "*" && type === TSCE_MSGO) {
    if (about.topic.startsWith(`$iothub/things/${thingId.value}/`)) {
      await nextTick();
      updateCurrentShadow();
    }
  }
});

const viewInBroker = () => {
  router.push({ name: "Broker", query: { clientId: thingId.value } });
};

const handleKickOutSelected = async () => {
  try {
    await ElMessageBox.confirm(
      t("things.kickOutConfirm", { id: thingId.value }),
      t("nav.kickOut"),
      {
        type: "warning",
        confirmButtonText: t("common.confirm"),
        cancelButtonText: t("common.cancel"),
      }
    );
  } catch (_err) {
    return;
  }
  try {
    await kickOutClient(thingId.value);
    ElMessage.success(t("common.success"));
    updateCurrentShadow();
  } catch (error) {
    console.error("error", error);
  }
};

onMounted(() => {
  if (shadow.value?.fromList) isFromList.value = true;
  getBasicInfo();
  updateCurrentShadow();
});
</script>

<style scoped lang="scss">
.thing-view {
  display: flex;
  flex-direction: column;
  width: 100%;
  height: 100%;
  overflow: hidden;
  background: transparent;
  color: var(--tio-text);

  .thing-summary {
    display: flex;
    justify-content: space-between;
    align-items: flex-start;
    gap: 18px;
    margin-bottom: 12px;
    padding: 0 2px 12px;
    border-bottom: 1px solid var(--tio-line);
    background: transparent;

    .thing-summary-main {
      display: flex;
      align-items: flex-start;
      gap: 14px;
      min-width: 0;
    }

    .thing-back-button {
      width: 30px;
      height: 30px;
      margin-top: 2px;
      border: 1px solid var(--tio-line);
      background: var(--tio-surface-soft);
      flex: 0 0 auto;
    }

    .thing-title-group {
      min-width: 0;
    }

    .thing-title-row {
      display: flex;
      align-items: center;
      gap: 10px;
      min-width: 0;

      h2 {
        margin: 0;
        overflow: hidden;
        color: var(--tio-text-strong);
        font-size: 20px;
        font-weight: 750;
        line-height: 1.25;
        text-overflow: ellipsis;
        white-space: nowrap;
      }
    }

    .thing-status-pill {
      display: inline-flex;
      align-items: center;
      gap: 7px;
      height: 24px;
      padding: 0 9px;
      border: 1px solid var(--tio-border);
      border-radius: 999px;
      color: var(--tio-muted);
      background: var(--tio-surface-soft);
      font-size: 12px;
      font-weight: 650;
      white-space: nowrap;

      i {
        width: 7px;
        height: 7px;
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

    .thing-meta-strip {
      display: flex;
      flex-wrap: wrap;
      gap: 8px;
      margin-top: 8px;
    }

    .thing-meta-chip {
      display: inline-flex;
      align-items: center;
      gap: 5px;
      max-width: 360px;
      color: var(--tio-muted);
      font-size: 12px;

      .el-icon {
        flex: 0 0 auto;
      }
    }

    .thing-summary-actions {
      display: flex;
      gap: 8px;
      flex: 0 0 auto;
    }
  }

  .thing-workspace {
    display: grid;
    grid-template-columns: 300px minmax(0, 1fr);
    gap: 16px;
    flex: 1;
    min-height: 0;
    overflow: hidden;
    padding: 16px;
    border-radius: var(--tio-radius-lg);
    background: var(--tio-bg-elevated);

    .thing-sidebar {
      display: flex;
      flex-direction: column;
      gap: 12px;
      min-height: 0;
      padding: 2px 16px 0 0;
      border-right: 1px solid var(--tio-line);
      overflow-y: auto;
    }

    .thing-side-section {
      padding: 0 0 14px;
      border-bottom: 1px solid var(--tio-line);
      background: transparent;

      &:last-child {
        border-bottom: 0;
      }

      h3 {
        margin: 0 0 12px;
        color: var(--tio-text-strong);
        font-size: 13px;
        font-weight: 750;
        letter-spacing: 0.02em;
      }

      .thing-side-toggle {
        display: flex;
        align-items: center;
        justify-content: space-between;
        width: 100%;
        padding: 4px 0;
        border: 0;
        background: transparent;
        color: var(--tio-text-strong);
        font-size: 13px;
        font-weight: 750;
        letter-spacing: 0.02em;
        cursor: pointer;
      }

      :deep(.key-value-item) {
        min-height: 30px;
        margin-top: 0;
        border-width: 0 0 1px;
        border-radius: 0;
        background: transparent;
        padding: 4px 0;

        &:last-child {
          border-bottom: 0;
        }
      }
    }

    .thing-action-stack {
      display: flex;
      flex-direction: column;
      gap: 12px;

      > .el-button {
        width: 100%;
        margin-left: 0;
      }
    }

    .thing-shadow-panel {
      display: flex;
      flex-direction: column;
      min-width: 0;
      min-height: 0;
      overflow: hidden;
      padding-left: 2px;
      background: transparent;

      .thing-shadow-state {
        flex: 1;
        min-height: 0;
        border-top: 1px solid var(--tio-line);
      }
    }
  }
}

@media (max-width: 1100px) {
  .thing-view {
    height: auto;
    overflow: visible;

    .thing-summary {
      flex-direction: column;
      gap: 12px;

      .thing-summary-main {
        flex-direction: column;
        gap: 10px;
      }

      .thing-title-row {
        align-items: flex-start;
        flex-direction: column;
      }

      .thing-summary-actions {
        align-self: flex-end;
      }
    }

    .thing-workspace {
      grid-template-columns: 1fr;
      overflow: visible;

      .thing-sidebar,
      .thing-shadow-panel {
        overflow: visible;
      }

      .thing-sidebar {
        padding-right: 0;
        padding-bottom: 12px;
        border-right: 0;
        border-bottom: 1px solid var(--tio-line);
      }

      .thing-shadow-panel {
        padding-left: 0;
      }
    }
  }
}

@media (max-width: 900px) {
  .thing-view {
    .thing-workspace {
      .thing-side-section {
        :deep(.key-value-item) {
          gap: 12px;
          align-items: flex-start;

          .key-value-label {
            flex: 0 0 auto;
            margin-right: 0;
            white-space: nowrap;
          }

          .key-value-value {
            flex: 1;
            max-width: none;
            min-width: 0;
            overflow-wrap: anywhere;
          }
        }
      }
    }
  }
}

@media (max-width: 640px) {
  .thing-view {
    .thing-summary {
      gap: 6px;
      margin-bottom: 10px;
      padding: 0 0 8px;

      .thing-summary-bar {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        justify-content: space-between;
        gap: 8px;
        width: 100%;
      }

      .thing-summary-bar-left {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        gap: 8px;
        flex: 1 1 auto;
        min-width: 0;
      }

      .thing-mobile-id {
        margin: 0;
        color: var(--tio-text-strong);
        font-size: 16px;
        font-weight: 700;
        line-height: 1.25;
        word-break: break-all;
      }

      .thing-back-button {
        margin-top: 0;
      }

      .thing-summary-actions {
        margin-left: auto;
        justify-content: flex-end;
      }

      .thing-meta-strip {
        margin-top: 4px;
      }
    }

    .thing-workspace {
      gap: 12px;
      padding: 10px;

      .thing-side-section {
        padding: 0 0 10px;
      }
    }
  }
}
</style>
