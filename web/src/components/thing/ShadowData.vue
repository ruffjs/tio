<template>
  <section class="shadow-state-card">
    <div class="shadow-state-card-header">
      <div class="shadow-state-card-head-left">
        <span>{{ $t('things.shadowData') }}</span>
        <el-switch
          v-if="isPhone"
          v-model="isJSONViewTreeMode"
          size="small"
          inline-prompt
          :active-text="$t('common.tree')"
          :inactive-text="$t('common.text')"
        />
      </div>
      <div class="shadow-state-card-buttons">
        <el-switch
          v-if="!isPhone"
          v-model="isJSONViewTreeMode"
          size="small"
          inline-prompt
          :active-text="$t('common.tree')"
          :inactive-text="$t('common.text')"
        />
        <el-divider direction="vertical" />
        <el-button size="small" @click="handleCompareState">{{ $t('things.compareState') }}</el-button>
        <el-button size="small" @click="handleCheckDelta">{{ $t('things.checkDelta') }}</el-button>
        <el-divider direction="vertical" />
        <el-button size="small" @click="emit('call', 'desire')">{{ $t('things.setDesired') }}</el-button>
        <el-button v-if="!isMobile" size="small" @click="handleSetReported">{{ $t('things.setReported') }}</el-button>
      </div>
    </div>
    <div class="shadow-state-card-main">
      <JSONEditor
        :mode="isJSONViewTreeMode ? 'tree' : 'text'"
        :model-value="JSON.stringify(currentShadow)"
        read-only
        class="shadow-state-card-code"
      />
    </div>
  </section>
  <ObjectViewer
    :visible="!!objectToBeView"
    :data="objectToBeView"
    :type="titleOfViewer"
    :as-tree="viewObjectAsTree"
    @close="handleCloseViewers"
  />
  <StateViewer
    :visible="!!selectedState"
    :data="selectedState"
    :type="titleOfViewer"
    @close="handleCloseViewers"
  />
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
import { computed, ref, shallowRef } from "vue";
import { ElMessageBox } from "element-plus";
import { diffState } from "@/utils/shadow";
import { genClientToken } from "@/utils/generators";
import ObjectViewer from "@/components/common/ObjectViewer.vue";
import StateViewer from "@/components/common/StateViewer.vue";
import MqttPublish from "@/components/thing/MqttPublishForThingView.vue";
import JSONEditor from "../common/JSONEditor.vue";
import useThingsAndShadows from "@/reactives/useThingsAndShadows";
import useLayout from "@/reactives/useLayout";
import useObjectViewer from "@/reactives/useObjectViewer";
import useMediaQuery from "@/reactives/useMediaQuery";

import useMqtt from "@/reactives/useMqtt";
import { TH_STATUS_CHG_EVT, TSCE_MQTT } from "@/utils/event";
import { genConnectedCallbackToken } from "@/utils/generators";
import useThingEvent from "@/reactives/useThingEvent";

const emit = defineEmits(["call"]);
const isMobile = useMediaQuery("(max-width: 900px)");
const isPhone = useMediaQuery("(max-width: 640px)");
const ccbt = shallowRef("");
const { currentShadow, updateCurrentShadow } = useThingsAndShadows();
const {
  delegateSharedStates,
  getConnConfigsByClientId,
  selectConnection,
  connect,
} = useMqtt();
const { activeToolKey, switchActiveTool, showMqttConnForm } = useLayout();
const {
  objectToBeView,
  titleOfViewer,
  viewObjectAsTree,
  viewObject,
  handleCloseViewer,
} = useObjectViewer();
const { onSomethingStatusChange } = useThingEvent();

const selectedState = ref(null);
const isJSONViewTreeMode = ref(false);
const isMqttPublishShown = ref(false);
const mqttPublishConnConf = ref(null);
const mqttPublishTitle = ref("");
const mqttPublishTopic = ref("");
const mqttPublishPayload = ref("");
const mqttPublishPaytype = ref("");

const handleCompareState = () => {
  selectedState.value = currentShadow.value.state;
  objectToBeView.value = null;
  titleOfViewer.value = "both";
};
const handleCheckDelta = () => {
  selectedState.value = null;
  const [hasDelta, delta] = diffState(currentShadow.value.state);
  if (hasDelta) {
    viewObject(delta, "Delta", true);
  } else {
    ElMessageBox.alert("These is no delta property", "No Delta", {
      confirmButtonText: "OK",
    });
  }
};
const handleCloseViewers = () => {
  selectedState.value = null;
  handleCloseViewer();
};
const handleCloseMqttPublish = () => {
  isMqttPublishShown.value = false;
  mqttPublishConnConf.value = null;
  mqttPublishTitle.value = "";
  mqttPublishTopic.value = "";
  mqttPublishPayload.value = "";
  mqttPublishPaytype.value = "";
};
const handleDoneMqttPublish = (err) => {
  console.log("set reported error", err);
  if (!err) handleCloseMqttPublish();
};
const showSetReportedForm = (config) => {
  ccbt.value = "";
  selectConnection(config);
  mqttPublishConnConf.value = config;
  mqttPublishTitle.value = "Set Reported";
  mqttPublishTopic.value = `$iothub/things/${currentShadow.value.thingId}/shadows/name/default/update`;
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
  mqttPublishPaytype.value = "JSON";
  isMqttPublishShown.value = true;
};

const confirmForCreateMqttClient = () => {
  ElMessageBox.confirm(
    "<p>No matching client yet, would you like to create one?</p><p>It will subscribe all suggested topics after connected.</p>",
    "Confirm",
    {
      // distinguishCancelAndClose: true,
      dangerouslyUseHTMLString: true,
      confirmButtonText: "Create",
      cancelButtonText: "Cancel",
    }
  )
    .then(() => {
      ccbt.value = showMqttConnForm(null, currentShadow.value.thingId);
    })
    .catch((action) => {
      console.log("Cancel to set reported", action);
    });
};
const confirmForConnectMqttClient = (config) => {
  ElMessageBox.confirm(
    "<p>No connected matching client yet, would you like to connect the first one of matching clients?</p><p>It will subscribe all suggested topics after connected.</p>",
    "Confirm",
    {
      // distinguishCancelAndClose: true,
      dangerouslyUseHTMLString: true,
      confirmButtonText: "Connect",
      cancelButtonText: "Cancel",
    }
  )
    .then(() => {
      ccbt.value = genConnectedCallbackToken();
      selectConnection(config);
      connect(config, ccbt.value);
    })
    .catch((action) => {
      console.log("Cancel to set reported", action);
    });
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
      // console.log("No actived Conn");
      confirmForConnectMqttClient(conns[0]);
    }
  } else {
    confirmForCreateMqttClient();
  }
};
onSomethingStatusChange(({ thingId, type, about }) => {
  // console.log(thingId, type, about);
  if (
    thingId === currentShadow.value.thingId &&
    about.connectedToken &&
    about.connectedToken === ccbt.value
  ) {
    switch (type) {
      case TSCE_MQTT:
        showSetReportedForm(about.connConfig);
        break;
    }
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
  background: transparent;

  .shadow-state-card-header {
    display: flex;
    justify-content: space-between;
    align-items: center;
    gap: 16px;
    padding: 12px 16px;
    border-bottom: 1px solid var(--tio-border);

    .shadow-state-card-head-left {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 12px;

      > span {
        color: var(--tio-text-strong);
        font-size: 13px;
        font-weight: 750;
        letter-spacing: 0.02em;
        white-space: nowrap;
      }
    }

    .shadow-state-card-buttons {
      display: flex;
      align-items: center;
      justify-content: flex-end;
      flex-wrap: wrap;
      gap: 8px;

      .el-button + .el-button {
        margin-left: 0;
      }
    }

    :deep(.el-switch) {
      --el-switch-off-color: var(--tio-muted);
    }

    .el-divider--vertical {
      margin: 0 4px;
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
      padding: 10px 4px;

      .shadow-state-card-buttons {
        justify-content: flex-start;
        gap: 6px;
      }

      .el-divider--vertical {
        display: none;
      }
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
