<template>
  <Teleport :to="teleport">
    <div class="mqtt-messages">
      <div v-if="messages.length" class="mqtt-messages-list">
        <div
          v-for="message in messages"
          class="mqtt-message"
          :class="['mqtt-message', message.out ? 'right' : 'left']"
        >
          <div class="mqtt-message-box">
            <div class="mqtt-message-meta">
              <span class="mqtt-message-meta-label">{{ $t('mqtt.topic') }}:</span>
              <span class="mqtt-message-meta-value">{{ message.topic }}</span>
              <span class="mqtt-message-meta-label qos">{{ $t('mqtt.qos') }}:</span>
              <span class="mqtt-message-meta-value retain">{{ message.qos }}</span>
              <span v-if="message.retain" class="mqtt-message-meta-label retain">{{ $t('mqtt.retained') }}</span>
              <button
                v-if="message.encoding === 'cbor'"
                type="button"
                class="mqtt-cbor-badge"
                :class="{ 'is-hex': hexModeIds.has(message.id) }"
                :disabled="!message.rawHex"
                @click="toggleHex(message.id)"
              >
                CBOR · {{ message.byteLength }}B<template v-if="message.rawHex"> · {{ hexModeIds.has(message.id) ? 'JSON' : 'HEX' }}</template>
              </button>
            </div>
            <div
              class="mqtt-message-data"
              :class="{ 'is-mono': message.encoding === 'cbor' }"
            >
              {{ formatMessagePayload(message) }}
            </div>
          </div>
          <div class="mqtt-message-time">{{ message.createAt }}</div>
        </div>
      </div>
      <div v-else class="mqtt-messages-empty"></div>
      <div class="mqtt-messages-filters">
        <el-radio-group v-model="filters.type" size="small">
          <el-radio
            v-for="item in typeOptions"
            :key="item.value"
            :label="item.value"
            :value="item.value"
            >{{ item.label }}</el-radio
          >
        </el-radio-group>
      </div>
      <div class="mqtt-messages-btns">
        <el-button icon="Delete" circle size="small" @click="handleClearMessages" />
        <el-button
          :icon="isGlobal ? 'Close' : 'FullScreen'"
          circle
          size="small"
          @click="switchTeleport(!isGlobal)"
        />
      </div>
    </div>
  </Teleport>
</template>

<script setup>
import { computed, nextTick, onMounted, onUnmounted, reactive, ref, watch } from "vue";
import { useI18n } from "vue-i18n";
import useMqtt from "@/reactives/useMqtt";
import { teleports } from "@/reactives/useLayout";
import { matchTopicMethod } from "@/utils/subs";

const { t } = useI18n();

const typeOptions = computed(() => [
  {
    value: "all",
    label: t('mqtt.all'),
  },
  {
    value: "in",
    label: t('mqtt.received'),
  },
  {
    value: "out",
    label: t('mqtt.published'),
  },
]);

const props = defineProps({
  filterTopic: {
    type: String,
    default: "",
  },
});
const { currentConnId, selectedConn, clearMessages } = useMqtt();
const teleport = ref(teleports.G);
const isGlobal = computed(() => teleport.value === teleports.G);
const filters = reactive({
  type: "all",
});
const messages = computed(() => {
  if (currentConnId.value) {
    return (
      selectedConn.value.messages?.filter((message) => {
        if (filters.type === "in" && message.out) {
          return false;
        }
        if (filters.type === "out" && !message.out) {
          return false;
        }
        if (props.filterTopic === "") {
          return true;
        }
        if (message.out) {
          return false;
        }
        return matchTopicMethod(message.topic, props.filterTopic);
      }) || []
    );
  }
  return [];
});
const hexModeIds = ref(new Set());
const toggleHex = (id) => {
  if (!id) return;
  const next = new Set(hexModeIds.value);
  if (next.has(id)) next.delete(id);
  else next.add(id);
  hexModeIds.value = next;
};
const formatMessagePayload = (message) => {
  if (
    message.encoding === "cbor" &&
    hexModeIds.value.has(message.id) &&
    message.rawHex
  ) {
    return message.rawHex;
  }
  return String(message.payload);
};

const handleClearMessages = () => {
  hexModeIds.value = new Set();
  clearMessages(selectedConn.value.config);
};
const switchTeleport = (toGlobal = false) => {
  const globalTeleport = document.querySelector(teleports.G);
  if (toGlobal) {
    globalTeleport.style.visibility = "visible";
    // globalTeleport.style.height = "66vh";
    teleport.value = teleports.G;
  } else {
    globalTeleport.style.visibility = "hidden";
    // globalTeleport.style.height = "100px";
    if (currentConnId.value) {
      teleport.value = teleports.D;
    } else {
      teleport.value = teleports.G;
    }
  }
};
const scrollToBottom = async () => {
  await nextTick();
  const list = document.querySelector(".mqtt-messages-list");
  if (list) {
    list.scrollTo({
      top: list.scrollHeight - list.clientHeight,
    });
  }
};

watch(teleport, scrollToBottom);
watch(currentConnId, () => {
  switchTeleport(false);
});
watch(
  selectedConn,
  () => {
    filters.type = "all";
    scrollToBottom();
  },
  { deep: true, immediate: true }
);
onMounted(() => {
  switchTeleport(false);
});
onUnmounted(() => {
  switchTeleport(false);
});
</script>

<style scoped lang="scss">
.mqtt-messages {
  position: relative;
  width: 100%;
  height: 100%;

  .mqtt-messages-list {
    width: 100%;
    height: 100%;
    padding: 10px;
    padding-top: 32px;
    overflow-x: hidden;
    overflow-y: auto;

    .mqtt-message {
      width: 100%;
      margin-bottom: 10px;
      .mqtt-message-box {
        width: 85%;
        height: auto;
        padding: 2px 5px;
        border: 1px solid var(--tio-border);
        background: var(--tio-surface-soft);
        border-radius: var(--tio-radius);
        color: var(--tio-text);
        font-size: 13px;
        overflow: hidden;

        .mqtt-message-meta {
          margin-bottom: 4px;
          color: var(--tio-muted);
          .mqtt-message-meta-label {
            margin-right: 6px;
            font-weight: 600;
            &.qos {
              margin-left: 16px;
            }
            &.retain {
              margin-left: 16px;
            }
          }
          .mqtt-message-meta-value {
            font-weight: 400;
          }
          .mqtt-cbor-badge {
            margin-left: 12px;
            padding: 1px 6px;
            border: 1px solid var(--tio-border);
            border-radius: 999px;
            background: var(--tio-accent-soft);
            color: var(--tio-link);
            font-family: var(--tio-mono);
            font-size: 10.5px;
            font-weight: 600;
            line-height: 1.4;
            cursor: pointer;

            &.is-hex {
              background: var(--tio-surface);
              color: var(--tio-text-strong);
            }

            &:disabled {
              cursor: default;
              opacity: 0.8;
            }
          }
        }

        .mqtt-message-data {
          width: 100%;
          height: auto;
          word-break: break-word;
          word-wrap: break-word;
          overflow: hidden;

          &.is-mono {
            font-family: var(--tio-mono);
            font-size: 12px;
            line-height: 1.45;
            white-space: pre-wrap;
          }
        }
      }
      .mqtt-message-time {
        line-height: 20px;
        font-size: 12px;
        font-weight: 500;
        color: var(--tio-muted);
      }

      &.left {
        .mqtt-message-box {
          margin-right: 15%;
          border-left: solid 5px var(--el-color-primary);
        }
        .mqtt-message-time {
          text-align: left;
        }
      }

      &.right {
        .mqtt-message-box {
          margin-left: 15%;
          border-right: solid 5px var(--el-color-success);
        }
        .mqtt-message-time {
          text-align: right;
        }
      }
    }
  }

  .mqtt-messages-filters {
    position: absolute;
    top: 2px;
    left: 5px;
    padding-left: 5px;
    background: var(--tio-surface-solid);
    .el-radio-group {
      // display: flex;
      .el-radio {
        margin-right: 12px;
      }
    }
  }

  .mqtt-messages-btns {
    position: absolute;
    top: 2px;
    right: 5px;

    .el-button + .el-button {
      margin-left: 5px;
    }
  }
}
</style>
