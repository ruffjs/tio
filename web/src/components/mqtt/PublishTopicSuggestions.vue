<template>
  <el-drawer
    :model-value="visible"
    :size="drawerSize"
    :title="t('mqtt.suggestedTemplates')"
    class="publish-topic-suggestions"
    modal-class="publish-topic-suggestions-mask"
    append-to-body
    @close="emit('close')"
  >
    <div class="publish-topic-proto-bar">
      <div v-if="canSwitchProtocol" class="proto-switch" role="tablist">
        <button
          type="button"
          role="tab"
          :aria-selected="serverProtocol === 'simple'"
          :class="{ 'is-active': serverProtocol === 'simple' }"
          @click="serverProtocol = 'simple'"
        >
          simple
        </button>
        <button
          type="button"
          role="tab"
          :aria-selected="serverProtocol === 'legacy'"
          :class="{ 'is-active': serverProtocol === 'legacy' }"
          @click="serverProtocol = 'legacy'"
        >
          legacy
        </button>
      </div>
      <el-tag v-else size="small" effect="plain">{{ effectiveProtocol }}</el-tag>
    </div>
    <div class="publish-topic-suggestions-list">
      <div
        v-for="suggestion in suggestions"
        :key="suggestion.code"
        class="publish-topic-suggestions-item"
        @click="handleSelect(suggestion)"
      >
        <div class="publish-topic-suggestions-name">
          {{ suggestion.name }}
          <el-tag size="small"> {{ suggestion.payloadType }}</el-tag>
        </div>
        <div class="publish-topic-suggestions-code">{{ suggestion.code }}</div>
      </div>
    </div>
  </el-drawer>
</template>

<script setup>
import { computed, ref } from "vue";
import { useStore } from "vuex";
import { useI18n } from "vue-i18n";
import { getPubTopics } from "@/utils/subs";
import { getDeployProtocolMode, resolveThingProtocol } from "@/utils/protocol";
import useMediaQuery from "@/reactives/useMediaQuery";

const emit = defineEmits(["close", "select"]);
const props = defineProps({
  visible: Boolean,
  connConfig: {
    type: [Object, null],
    required: true,
  },
});
const store = useStore();
const { t } = useI18n();
const isMobile = useMediaQuery("(max-width: 900px)");
const drawerSize = computed(() =>
  isMobile.value ? "100%" : "calc(50vw - 250px)"
);
const isThing = computed(() => props.connConfig?.userrole === "thing");
const deployMode = computed(() => getDeployProtocolMode(store.state.app.tioConfig));
const serverProtocol = ref("simple");
const canSwitchProtocol = computed(() => !isThing.value && deployMode.value === "dual");
const effectiveProtocol = computed(() => {
  if (isThing.value) {
    return resolveThingProtocol(
      props.connConfig?.username,
      store.state.app.things,
      store.state.app.tioConfig
    );
  }
  if (deployMode.value === "dual") return serverProtocol.value;
  return deployMode.value;
});
const suggestions = computed(() =>
  getPubTopics(isThing.value ? "thing" : "server", effectiveProtocol.value)
);

const handleSelect = (suggestion) => {
  let thingId = "+";
  if (isThing.value) {
    thingId = props.connConfig?.username;
  }
  emit("select", {
    topic: suggestion.topicResolver({ thingId }),
    paytype: suggestion.payloadType,
    payload: suggestion.payloadResolver({ thingId }),
  });
};
</script>

<style scoped lang="scss">
.publish-topic-suggestions {
  .publish-topic-proto-bar {
    display: flex;
    align-items: center;
    margin-bottom: 10px;
  }

  .proto-switch {
    display: inline-flex;
    padding: 2px;
    border: 1px solid var(--tio-border);
    border-radius: var(--tio-radius);
    background: var(--tio-surface-soft);

    button {
      padding: 2px 10px;
      border: 0;
      border-radius: 4px;
      background: transparent;
      color: var(--tio-muted);
      font-size: 12px;
      font-weight: 600;
      cursor: pointer;

      &.is-active {
        background: var(--tio-surface);
        color: var(--tio-text-strong);
      }
    }
  }

  .publish-topic-suggestions-list {
    width: 100%;
    height: auto;
    .publish-topic-suggestions-item {
      width: 100%;
      height: auto;

      margin-bottom: 10px;
      padding: 3px 5px;
      border-radius: 4px;
      background-color: rgba($color: #000000, $alpha: 0.05);
      cursor: pointer;
      .publish-topic-suggestions-name {
        display: flex;
        flex-direction: row;
        justify-content: space-between;
        align-items: center;

        width: 100%;
        height: 28px;
        padding-bottom: 3px;
        border-bottom: solid 1px rgba($color: #ffffff, $alpha: 1);
        line-height: 24px;
        font-size: 13px;
        font-weight: 600;
      }
      .publish-topic-suggestions-code {
        width: 100%;
        height: auto;
        padding: 5px 0;
        line-height: 15px;
        font-size: 12px;
        font-weight: 600;
        color: var(--tio-muted);
        word-break: break-all;
        word-wrap: break-word;
      }
    }
  }
}
</style>
<style lang="scss">
.el-overlay.publish-topic-suggestions-mask {
  background-color: var(--el-mask-color);
}
.publish-topic-suggestions {
  .el-drawer__header {
    margin-bottom: 10px;
    .el-drawer__title {
      font-weight: 700;
    }
  }
  .el-drawer__body {
    padding: 0 var(--el-drawer-padding-primary) 10px;
  }
}
</style>
