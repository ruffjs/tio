<template>
  <div v-for="field in fields" class="key-value-item">
    <div class="key-value-label">{{ field.label }}</div>
    <div class="key-value-value">
      <div v-if="field.type === 'boolean'" class="key-value-boolean">
        <el-icon v-if="data[field.key]" color="var(--tio-success)" size="18"
          ><Open
        /></el-icon>
        <el-icon v-else color="var(--tio-muted)" size="18"><TurnOff /></el-icon>
      </div>
      <div v-else-if="field.type === 'tag'" class="key-value-tag">
        <el-tag size="small">{{ data[field.key] }}</el-tag>
      </div>
      <div v-else-if="field.type === 'password'" class="key-value-password">
        <KeyValuePassItem :value="data[field.key]" />
      </div>
      <div v-else-if="field.type === 'time'" class="key-value-time">
        <KeyValueTimeItem :time="data[field.key]" />
      </div>
      <div v-else class="key-value-string">{{ data[field.key] }}</div>
    </div>
  </div>
</template>

<script setup lang="ts">
import KeyValuePassItem from "./KeyValuePassItem.vue";
import KeyValueTimeItem from "./KeyValueTimeItem.vue";

defineProps({
  fields: {
    type: Array as () => Array<{
      key: string;
      label: string;
      type: "string" | "boolean" | "tag" | "password" | "time";
    }>,
    required: true,
  },
  data: {
    type: Object as () => Record<string, any>,
    required: true,
  },
});
</script>

<style scoped lang="scss">
.key-value-item {
  display: flex;
  flex-direction: row;
  justify-content: space-between;
  align-items: center;
  gap: 12px;
  width: 100%;
  min-height: 32px;
  padding: 6px 0;
  border: 0;
  border-bottom: 1px solid var(--tio-border);
  border-radius: 0;
  background: transparent;
  color: var(--tio-text);

  &:last-child {
    border-bottom: 0;
    padding-bottom: 0;
  }

  .key-value-label {
    flex: 0 0 auto;
    font-size: 12px;
    font-weight: 500;
    color: var(--tio-muted);
    white-space: nowrap;
  }

  .key-value-value {
    flex: 1;
    min-width: 0;
    font-size: 12px;
    color: var(--tio-text-strong);
    text-align: right;
    overflow-wrap: anywhere;

    .key-value-string {
      line-height: 20px;
    }

    .key-value-boolean {
      display: inline-flex;
      align-items: center;
      height: 20px;
    }
  }
}
</style>
