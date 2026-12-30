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
          <el-tooltip :content="$t('things.reloadData')">
            <el-button icon="RefreshRight" plain circle @click="refreshThingData" />
          </el-tooltip>
          <el-dropdown trigger="click" popper-class="thing-more-dropdown" @command="handleMoreCommand">
            <el-button icon="MoreFilled" plain circle :aria-label="$t('common.more')" />
            <template #dropdown>
              <el-dropdown-menu>
                <el-dropdown-item v-if="shadow?.connected" command="kickOut" class="danger-menu-item">
                  <el-icon><RemoveFilled /></el-icon>
                  <span>{{ $t('nav.kickOut') }}</span>
                </el-dropdown-item>
                <el-dropdown-item command="delete" class="danger-menu-item">
                  <el-icon><Delete /></el-icon>
                  <span>{{ $t('things.deleteThing') }}</span>
                </el-dropdown-item>
              </el-dropdown-menu>
            </template>
          </el-dropdown>
        </div>
      </template>
      <template v-else>
        <div class="thing-summary-bar">
          <el-button class="thing-back-button" link circle icon="Back" @click="handleBack2List" />
          <span
            class="thing-status-dot"
            :class="{ connected: shadow?.connected }"
            :title="shadow?.connected ? $t('things.connected') : $t('things.disconnected')"
            :aria-label="shadow?.connected ? $t('things.connected') : $t('things.disconnected')"
          ></span>
          <h2 class="thing-mobile-id">{{ thingId }}</h2>
          <div class="thing-summary-actions">
            <el-button icon="RefreshRight" plain circle :aria-label="$t('things.reloadData')"
              @click="refreshThingData" />
            <el-dropdown trigger="click" popper-class="thing-more-dropdown" @command="handleMoreCommand">
              <el-button icon="MoreFilled" plain circle :aria-label="$t('common.more')" />
              <template #dropdown>
                <el-dropdown-menu>
                  <el-dropdown-item command="edit">
                    <el-icon><Edit /></el-icon>
                    <span>{{ $t('things.editThing') }}</span>
                  </el-dropdown-item>
                  <el-dropdown-item v-if="shadow?.connected" command="broker">
                    <el-icon><Connection /></el-icon>
                    <span>{{ $t('things.viewInBroker') }}</span>
                  </el-dropdown-item>
                  <el-dropdown-item v-if="shadow?.connected" command="kickOut" divided class="danger-menu-item">
                    <el-icon><RemoveFilled /></el-icon>
                    <span>{{ $t('nav.kickOut') }}</span>
                  </el-dropdown-item>
                  <el-dropdown-item command="delete" :divided="!shadow?.connected" class="danger-menu-item">
                    <el-icon><Delete /></el-icon>
                    <span>{{ $t('things.deleteThing') }}</span>
                  </el-dropdown-item>
                </el-dropdown-menu>
              </template>
            </el-dropdown>
          </div>
        </div>
        <div v-if="thing.remoteAddr || thing.version" class="thing-meta-strip is-mobile-meta">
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
          <div v-if="!isMobile || basicInfoOpen" :class="{ 'thing-basic-body': isMobile }">
            <KeyValueDisplayer :data="metaData" :fields="metaFields" />
          </div>
        </section>

        <section class="thing-side-section" :class="{ 'is-action-only': isMobile }">
          <h3 v-if="!isMobile">{{ $t('things.actions') }}</h3>
          <div class="thing-action-stack">
            <el-button class="thing-method-btn" icon="TopRight" @click="invokeVisible = true" block>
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
import useMqtt from "@/reactives/useMqtt";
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
  delThing,
} = useThingsAndShadows();
const { removeConnectionsByClientId } = useMqtt();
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
    if (
      about.topic.startsWith(`$iothub/things/${thingId.value}/`) ||
      about.topic.startsWith(`tio/${thingId.value}/`)
    ) {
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

const handleMoreCommand = (command) => {
  if (command === "edit") {
    editVisible.value = true;
  } else if (command === "broker") {
    viewInBroker();
  } else if (command === "kickOut") {
    handleKickOutSelected();
  } else if (command === "delete") {
    handleDeleteThing();
  }
};

const handleDeleteThing = async () => {
  try {
    await ElMessageBox.confirm(
      t("things.deleteThingConfirmWithId", { id: thingId.value }),
      t("common.confirmDelete"),
      {
        type: "warning",
        confirmButtonText: t("common.delete"),
        cancelButtonText: t("common.cancel"),
        confirmButtonClass: "el-button--danger",
      }
    );
  } catch (_err) {
    return;
  }
  const ok = await delThing(thingId.value);
  if (ok) {
    removeConnectionsByClientId(thingId.value);
    ElMessage.success(t("common.success"));
    router.replace("/");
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
    align-items: center;
    gap: 16px;
    margin-bottom: 14px;
    padding: 2px 0 4px;
    background: transparent;

    .thing-summary-main {
      display: flex;
      align-items: center;
      gap: 12px;
      min-width: 0;
    }

    .thing-back-button {
      width: 32px;
      height: 32px;
      border: 1px solid var(--tio-border);
      background: var(--tio-surface);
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
        font-size: 19px;
        font-weight: 700;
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
      align-items: center;
      gap: 8px;
      flex: 0 0 auto;

      :deep(.el-button.is-circle) {
        width: 32px;
        height: 32px;
      }

      :deep(.el-button + .el-button) {
        margin-left: 0;
      }
    }
  }

  .thing-workspace {
    display: grid;
    grid-template-columns: 300px minmax(0, 1fr);
    gap: 14px;
    flex: 1;
    min-height: 0;
    overflow: hidden;
    padding: 0;
    background: transparent;

    .thing-sidebar {
      display: flex;
      flex-direction: column;
      gap: 12px;
      min-height: 0;
      padding: 0;
      overflow-y: auto;
    }

    .thing-side-section {
      padding: 14px 16px;
      border: 1px solid var(--tio-border);
      border-radius: var(--tio-radius-lg);
      background: var(--tio-surface);

      &.is-action-only {
        padding: 0;
        border: 0;
        background: transparent;
      }

      h3 {
        margin: 0 0 10px;
        color: var(--tio-text-strong);
        font-size: 13px;
        font-weight: 650;
        letter-spacing: 0.01em;
      }

      .thing-side-toggle {
        display: flex;
        align-items: center;
        justify-content: space-between;
        width: 100%;
        padding: 0;
        border: 0;
        background: transparent;
        color: var(--tio-text-strong);
        font-size: 13px;
        font-weight: 650;
        letter-spacing: 0.01em;
        cursor: pointer;
      }

      .thing-basic-body {
        margin-top: 10px;
        padding-top: 6px;
        border-top: 1px solid var(--tio-border);
      }
    }

    .thing-action-stack {
      display: flex;
      flex-direction: column;
      gap: 0;

      > .el-button {
        width: 100%;
        margin-left: 0;
      }

      .thing-method-btn {
        min-height: 40px;
        border-color: var(--tio-border);
        background: var(--tio-surface);
        font-weight: 500;
      }
    }

    .thing-shadow-panel {
      display: flex;
      flex-direction: column;
      gap: 12px;
      min-width: 0;
      min-height: 0;
      overflow: hidden;
      padding: 0;
      background: transparent;

      .thing-shadow-state {
        flex: 1;
        min-height: 0;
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
      align-items: stretch;
      gap: 10px;

      .thing-summary-main {
        align-items: center;
        gap: 10px;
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
    }
  }
}

@media (max-width: 900px) {
  .thing-view {
    .thing-workspace {
      gap: 10px;

      .thing-sidebar,
      .thing-shadow-panel {
        gap: 10px;
      }
    }
  }
}

@media (max-width: 640px) {
  .thing-view {
    .thing-summary {
      gap: 6px;
      margin-bottom: 10px;
      padding: 0 0 10px;

      .thing-summary-bar {
        display: flex;
        flex-wrap: nowrap;
        align-items: center;
        gap: 8px;
        width: 100%;
      }

      .thing-status-dot {
        width: 9px;
        height: 9px;
        flex: 0 0 auto;
        border-radius: 50%;
        background: var(--tio-muted);
        box-shadow: 0 0 0 3px var(--tio-surface-soft);

        &.connected {
          background: var(--tio-success);
          box-shadow: 0 0 0 3px var(--tio-success-soft);
        }
      }

      .thing-mobile-id {
        flex: 1;
        min-width: 0;
        margin: 0;
        overflow: hidden;
        color: var(--tio-text-strong);
        font-size: 16px;
        font-weight: 700;
        line-height: 1.25;
        text-overflow: ellipsis;
        white-space: nowrap;
      }

      .thing-back-button {
        margin-top: 0;
      }

      .thing-summary-actions {
        gap: 6px;
        flex: 0 0 auto;
        justify-content: flex-end;

        :deep(.el-button.is-circle) {
          width: 32px;
          height: 32px;
        }
      }

      .thing-meta-strip.is-mobile-meta {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        gap: 6px 10px;
        margin-top: 2px;
        padding-left: 38px;
      }

      .thing-status-pill {
        height: 22px;
        padding: 0 8px;
        font-size: 11px;
      }
    }

    .thing-workspace {
      gap: 10px;
      padding: 0;

      .thing-side-section {
        padding: 12px 14px;

        &.is-action-only {
          padding: 0;
        }
      }
    }
  }
}
</style>

<style lang="scss">
.thing-more-dropdown .danger-menu-item {
  color: var(--tio-danger);

  &:hover,
  &:focus {
    background: var(--tio-danger-soft);
    color: var(--tio-danger);
  }
}
</style>
