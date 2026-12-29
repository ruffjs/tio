<template>
  <el-dialog
    :model-value="visible"
    :title="title"
    @close="emit('close')"
    width="max(70vw, 840px)"
    class="object-view-dialog"
    append-to-body
  >
    <template #footer>
      <span class="object-view-dialog-footer">
        <template v-if="type !== 'both'">
          <el-button v-if="comparing" @click="comparing = false">
            {{ type === "reported" ? "Reported" : "Desired" }} Only
          </el-button>
          <el-button v-else="comparing" @click="comparing = true"> Compare </el-button>
        </template>
        <el-button type="primary" @click="emit('close')"> Close </el-button>
      </span>
    </template>
    <div class="object-view-contents">
      <div class="object-view-pane object-view-left">
        <div v-if="comparing" class="object-view-pane-label">{{ label1 }}</div>
        <JSONEditor
          mode="tree"
          :model-value="content1"
          read-only
          class="object-view-editor"
        />
      </div>
      <div v-if="comparing" class="object-view-pane object-view-right">
        <div class="object-view-pane-label">{{ label2 }}</div>
        <JSONEditor
          mode="tree"
          :model-value="content2"
          read-only
          class="object-view-editor"
        />
      </div>
    </div>
  </el-dialog>
</template>

<script setup>
import { computed, watch, ref } from "vue";
import JSONEditor from "./JSONEditor.vue";

const emit = defineEmits(["close"]);
const props = defineProps({
  visible: Boolean,
  data: Object,
  type: String,
});

const comparing = ref(false);
const content1 = ref("");
const content2 = ref("");
const label1 = computed(() => (props.type === "reported" ? "Reported" : "Desired"));
const label2 = computed(() => (props.type === "reported" ? "Desired" : "Reported"));
const title = computed(
  () =>
    `View State (${
      props.type === "both"
        ? "Both Desired & Reported"
        : props.type === "reported"
        ? "Reported"
        : "Desired"
    })`
);

watch(
  props,
  () => {
    if (props.visible && props.type && props.data) {
      if (props.type === "reported") {
        content1.value = JSON.stringify(props.data.reported, null, 2);
        content2.value = JSON.stringify(props.data.desired, null, 2);
      } else {
        if (props.type === "both") {
          comparing.value = true;
        }
        content1.value = JSON.stringify(props.data.desired, null, 2);
        content2.value = JSON.stringify(props.data.reported, null, 2);
      }
    }
  },
  { deep: true, immediate: true }
);
</script>
<style lang="scss"></style>

<style scoped lang="scss">
.object-view-pane {
  display: flex;
  flex-direction: column;
  flex: 1;
  min-width: 0;
  min-height: 0;
}

.object-view-pane-label {
  flex: 0 0 auto;
  margin-bottom: 4px;
  color: var(--tio-muted);
  font-size: 12px;
  font-weight: 700;
}

.object-view-editor {
  flex: 1;
  min-height: 0;
}
</style>
