<template>
  <el-dialog
    :model-value="visible"
    :title="isCreate ? $t('mqtt.addSubscription') : $t('mqtt.editSubscription')"
    width="50vw"
    class="subscriptions-form"
    append-to-body
    @close="hideMqttSubsForm"
  >
    <template #footer>
      <span class="subscriptions-form-footer">
        <el-button @click="hideMqttSubsForm">{{ $t('common.cancel') }}</el-button>
        <el-button type="primary" @click="handleSubscribe">{{ $t('mqtt.subscribe') }}</el-button>
      </span>
    </template>
    <el-form ref="formRef" :model="form" :rules="rules" class="subscriptions-form-main">
      <el-row :gutter="20">
        <el-col :span="24">
          <el-form-item :label-width="formLabelWidth" :label="$t('mqtt.alias')" prop="name">
            <el-input v-model.trim="form.name" :disabled="form.keep" size="small" />
          </el-form-item>
        </el-col>
        <el-col :span="24">
          <el-form-item
            :label-width="formLabelWidth"
            :label="$t('mqtt.topic')"
            prop="topic"
            :class="['subscriptions-form-topic', form.keep ? 'for-keep-subs' : '']"
          >
            <el-input
              v-model.trim="form.topic"
              :disabled="form.keep"
              type="textarea"
              :placeholder="topicPlaceholder"
              size="small"
            >
            </el-input>
            <div class="mqtt-tpls-btn">
              <el-button
                :disabled="form.keep"
                size="small"
                plain
                @click="toggleTplsCardVisable"
                >{{ $t('mqtt.suggestions') }}</el-button
              >
            </div>
            <div v-if="isTplsCardVisable" class="mqtt-tpls-list">
              <div class="mqtt-tpls-head">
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
              <div
                v-for="item in topics"
                :key="item.topic"
                class="mqtt-tpls-item"
                @click="handleSelectTopic(item)"
              >
                <el-tag class="mqtt-tpls-name">{{ item.name }}</el-tag>
                <span class="mqtt-tpls-code">{{ item.topic }}</span>
              </div>
            </div>
          </el-form-item>
        </el-col>
        <el-col :span="24">
          <el-form-item :label-width="formLabelWidth" label="QoS" prop="qos">
            <el-select class="qos-select" v-model="form.qos" size="small">
              <el-option
                v-for="qos in qosOptions"
                :key="qos.value"
                :label="getLabel(qos)"
                :value="qos.value"
              >
                <span style="float: left">{{ qos.value }}</span>
                <span style="float: right; color: #8492a6; margin-left: 12px">{{
                  getLabel(qos)
                }}</span>
              </el-option>
            </el-select>
          </el-form-item>
        </el-col>

        <!-- MQTT 5.0 -->
        <template v-if="connConfig?.mqttVersion === '5.0'">
          <el-col :span="24">
            <el-form-item
              :label-width="formLabelWidthMqtt5"
              label="Subscription Identifier"
              prop="subscriptionIdentifier"
            >
              <el-input
                size="small"
                type="number"
                v-model.number="form.subscriptionIdentifier"
              >
              </el-input>
            </el-form-item>
          </el-col>
          <el-col :span="24">
            <el-form-item
              :label-width="formLabelWidthMqtt5"
              label="No Local flag"
              prop="nl"
            >
              <el-radio-group v-model="form.nl">
                <el-radio :label="true">true</el-radio>
                <el-radio :label="false">false</el-radio>
              </el-radio-group>
            </el-form-item>
          </el-col>
          <el-col :span="24">
            <el-form-item
              :label-width="formLabelWidthMqtt5"
              label="Retain as Published flag"
              prop="rap"
            >
              <el-radio-group v-model="form.rap">
                <el-radio :label="true">true</el-radio>
                <el-radio :label="false">false</el-radio>
              </el-radio-group>
            </el-form-item>
          </el-col>
          <el-col :span="24">
            <el-form-item
              :label-width="formLabelWidthMqtt5"
              label="Retain Handling"
              prop="rh"
            >
              <el-select v-model="form.rh" size="small">
                <el-option
                  v-for="retainOps in [0, 1, 2]"
                  :key="retainOps"
                  :label="retainOps"
                  :value="retainOps"
                >
                </el-option>
              </el-select>
            </el-form-item>
          </el-col>
        </template>
      </el-row>
    </el-form>
  </el-dialog>
</template>

<script setup>
import { computed, ref, reactive, watch } from "vue";
import { useStore } from "vuex";
import { qosOptions } from "@/configs/tool";
import { getSubTopics } from "@/utils/subs";
import { getDeployProtocolMode, resolveThingProtocol } from "@/utils/protocol";
import useLayout from "@/reactives/useLayout";
import { useI18n } from 'vue-i18n';

const store = useStore();
const { t } = useI18n();

const formLabelWidth = "80px";
const formLabelWidthMqtt5 = "180px";
const initModel = {
  keep: false,
  id: "",
  topic: "",
  qos: 0,
  name: "",
  subscriptionIdentifier: undefined,
  nl: undefined,
  rap: undefined,
  rh: undefined,
};
const rules = {
  name: [{ max: 20, message: "Length should not greater than 20", trigger: "blur" }],
  topic: [{ required: true, message: "Please Input" }],
  qos: [{ required: true, message: "Please Select" }],
};
const emit = defineEmits(["submit"]);
const {
  isSubsFormVisible: visible,
  subsConnConfig: connConfig,
  subsFormData: formData,
  hideMqttSubsForm,
} = useLayout();
const formRef = ref();
const form = reactive({ ...initModel });

const isEdit = computed(() => formData.value !== null);
const isCreate = computed(() => formData.value === null);
const isThing = computed(() => connConfig.value?.userrole === "thing");
const deployMode = computed(() => getDeployProtocolMode(store.state.app.tioConfig));
const serverProtocol = ref("simple");
const canSwitchProtocol = computed(() => !isThing.value && deployMode.value === "dual");
const effectiveProtocol = computed(() => {
  if (isThing.value) {
    return resolveThingProtocol(
      connConfig.value?.username,
      store.state.app.things,
      store.state.app.tioConfig
    );
  }
  if (deployMode.value === "dual") return serverProtocol.value;
  return deployMode.value;
});
const topicPlaceholder = computed(() =>
  effectiveProtocol.value === "simple" ? "tio/+/down/+" : "$iothub/things/#"
);
const topics = computed(() => {
  const role = isThing.value ? "thing" : "server";
  const targetId = isThing.value ? connConfig.value?.username : "+";
  return getSubTopics(role, effectiveProtocol.value).map(({ name, topicResolver }) => ({
    name,
    topic: topicResolver({ thingId: targetId }),
  }));
});

const isTplsCardVisable = ref(false);
const toggleTplsCardVisable = () => {
  isTplsCardVisable.value = !isTplsCardVisable.value;
};

const handleSelectTopic = (t) => {
  isTplsCardVisable.value = false;
  form.name = t.name;
  form.topic = t.topic;
};

const getLabel = (item) => {
  return item.labelLocale ? t(item.labelLocale) : item.label
}

const handleSubscribe = async () => {
  if (!formRef.value) return;
  try {
    const valid = await formRef.value.validate();
    if (valid) {
      emit("submit", JSON.parse(JSON.stringify(form)));
    }
  } catch (error) {
    console.error("validate error!", error);
  }
};

watch(
  [visible, connConfig, formData],
  () => {
    if (visible.value) {
      if (isCreate.value) {
        Object.assign(form, initModel);
      } else if (isEdit.value && formData.value) {
        const { id, keep, topic, opts, name } = formData.value;
        Object.assign(form, {
          id,
          topic,
          qos: opts.qos,
          name: name || "",
          keep: keep || false,
          nl: opts.qos || undefined,
          rap: opts.qos || undefined,
          rh: opts.qos || undefined,
          subscriptionIdentifier: opts.properties?.subscriptionIdentifier || undefined,
        });
      }
    }
  },
  { immediate: true, deep: true }
);
</script>

<style scoped lang="scss">
.subscriptions-form {
  position: fixed;
  top: 30vh;
  right: 110vw;
  width: 44vw;
  // height: 60vh;
  opacity: 0;
  box-shadow: none;
  transition: right ease-in-out 0.2s, top ease-in-out 0.2s, opacity ease-in-out 0.2s;
  z-index: 10;

  .el-form.subscriptions-form-main {
    width: 100%;
    .el-form-item {
      margin-bottom: 14px;
    }

    .el-select,
    .el-input-number {
      width: 100%;
    }

    .el-form-item.subscriptions-form-topic {
      .mqtt-tpls-btn {
        position: absolute;
        line-height: 18px;
        top: 3px;
        right: 5px;
        opacity: 0;
        transition: opacity ease-in-out 0.2s;
        .el-button--small {
          --el-button-size: 18px;
          padding: 2px 5px;
        }
      }
      .mqtt-tpls-list {
        position: absolute;
        top: 26px;
        right: 5px;
        width: 34vw;
        height: 40vh;
        padding: 5px 10px;
        background: var(--tio-surface-solid);
        overflow-x: hidden;
        overflow-y: auto;
        border: 1px solid var(--tio-border);
        box-shadow: none;
        z-index: 100;

        .mqtt-tpls-head {
          display: flex;
          align-items: center;
          justify-content: space-between;
          padding: 4px 0 6px;
          border-bottom: 1px solid var(--tio-border);
        }

        .proto-switch {
          display: inline-flex;
          padding: 2px;
          border: 1px solid var(--tio-border);
          border-radius: var(--tio-radius);
          background: var(--tio-surface-soft);

          button {
            padding: 1px 8px;
            border: 0;
            border-radius: 4px;
            background: transparent;
            color: var(--tio-muted);
            font-size: 11px;
            font-weight: 600;
            cursor: pointer;

            &.is-active {
              background: var(--tio-surface);
              color: var(--tio-text-strong);
            }
          }
        }

        .mqtt-tpls-item {
          line-height: 24px;
          margin: 3px 0;
          padding: 5px 0;
          border-bottom: 1px solid var(--tio-border);
          cursor: pointer;
          .mqtt-tpls-name {
            float: left;
            margin-right: 6px;
            padding: 1px 6px;
            line-height: 20px;
          }
          .mqtt-tpls-code {
            word-break: break-all;
            word-wrap: break-word;
            font-size: 13px;
            font-weight: 600;
            color: var(--tio-muted);
          }
        }
      }
    }

    .el-form-item.subscriptions-form-topic:hover,
    .el-form-item.subscriptions-form-topic:has(textarea:focus) {
      .mqtt-tpls-btn {
        opacity: 1;
      }
    }
    .el-form-item.subscriptions-form-topic.for-keep-subs:hover {
      .mqtt-tpls-btn {
        opacity: 0;
      }
    }
  }

  .subscriptions-form-footer {
    button:first-child {
      margin-right: 10px;
    }
  }
}
// }
</style>

<style lang="scss">
.subscriptions-form {
  .el-form.subscriptions-form-main {
    .el-form-item {
      .el-form-item__error {
        margin-top: -2px;
        padding-top: 0;
      }
    }
    .el-form-item.subscriptions-form-topic {
      .el-textarea {
        textarea.el-textarea__inner {
          padding-right: 85px;
        }
      }
      &.for-keep-subs {
        .el-textarea {
          textarea.el-textarea__inner {
            padding-right: 11px;
          }
        }
      }
    }
  }
}
</style>
