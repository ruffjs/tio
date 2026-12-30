<template>
  <div v-if="isReadOnlyText" class="json-readonly-viewer" :class="{ 'is-dark': isDark }">
    <div v-if="parsedReadOnly.ok" class="json-readonly-lines">
      <div
        v-for="line in readOnlyView.lines"
        :key="line.id"
        class="json-line"
      >
        <span
          class="json-ln"
          :style="{ minWidth: lineNoCh }"
          aria-hidden="true"
        >
          {{ line.lineNo }}
        </span>
        <button
          v-if="line.kind === 'open' || line.kind === 'collapsed'"
          type="button"
          class="json-fold-btn"
          :class="{ 'is-collapsed': line.kind === 'collapsed' }"
          :aria-expanded="line.kind === 'open'"
          :aria-label="line.kind === 'collapsed' ? 'Expand' : 'Collapse'"
          @click="toggleFold(line.path)"
        >
          <svg viewBox="0 0 10 10" width="9" height="9" fill="currentColor" aria-hidden="true">
            <path d="M2 3.2L5 6.8L8 3.2Z" />
          </svg>
        </button>
        <span v-else class="json-fold-spacer" aria-hidden="true"></span>
        <span class="json-content" :style="{ paddingLeft: `${line.depth * 14}px` }">
          <template v-if="line.key !== null && line.key !== undefined">
            <button
              v-if="line.kind === 'open' || line.kind === 'collapsed'"
              type="button"
              class="json-key-btn"
              @click="toggleFold(line.path)"
            >
              <span class="tok-key">{{ JSON.stringify(line.key) }}</span>
            </button>
            <span v-else class="tok-key">{{ JSON.stringify(line.key) }}</span>
            <span class="tok-punct">: </span>
          </template>
          <span v-if="line.kind === 'open'" class="tok-punct">{{ line.open }}</span>
          <span v-else-if="line.kind === 'close'" class="tok-punct">{{ line.close }}</span>
          <button
            v-else-if="line.kind === 'collapsed'"
            type="button"
            class="json-collapsed-pill"
            @click="toggleFold(line.path)"
          >
            {{ line.open }} … {{ line.count }} {{ line.close }}
          </button>
          <span v-else-if="line.kind === 'empty'" class="tok-punct">{{ line.text }}</span>
          <span v-else :class="line.valClass">{{ line.text }}</span>
          <span v-if="line.comma" class="tok-punct">,</span>
        </span>
      </div>
    </div>
    <pre v-else class="json-readonly-code">{{ formattedText }}</pre>
  </div>
  <JsonEditorVue
    v-else
    v-model="object"
    :mode="mode"
    :main-menu-bar="false"
    :navigation-bar="readOnly"
    :status-bar="false"
    :read-only="readOnly"
    :class="editorClass"
    @change="onChange"
  />
</template>

<script setup>
import { computed, defineAsyncComponent, ref, watch } from "vue";
import "vanilla-jsoneditor/themes/jse-theme-dark.css";
import useTheme from "@/reactives/useTheme";

const JsonEditorVue = defineAsyncComponent(() => import("json-editor-vue"));

const error = ref(null);
const object = ref({});
const content = ref("{}");
const collapsedPaths = ref(new Set());
const { isDark } = useTheme();
const emit = defineEmits(["update:modelValue", "update:hasError"]);
const props = defineProps({
  mode: {
    type: String,
    default: "text",
  },
  modelValue: {
    type: String,
    default: "{}",
  },
  hasError: {
    type: Boolean,
    default: false,
  },
  readOnly: Boolean,
});

const isReadOnlyText = computed(() => props.readOnly && props.mode === "text");

const formattedText = computed(() => {
  if (typeof props.modelValue === "string") {
    try {
      return JSON.stringify(JSON.parse(props.modelValue || '""'), null, 2);
    } catch (_err) {
      return props.modelValue;
    }
  }
  return "{}";
});

const parsedReadOnly = computed(() => {
  if (!isReadOnlyText.value || typeof props.modelValue !== "string") {
    return { ok: false, value: null };
  }
  if (props.modelValue.length > 200000) {
    return { ok: false, value: null };
  }
  try {
    return { ok: true, value: JSON.parse(props.modelValue) };
  } catch (_err) {
    return { ok: false, value: null };
  }
});

const toggleFold = (path) => {
  const next = new Set(collapsedPaths.value);
  if (next.has(path)) next.delete(path);
  else next.add(path);
  collapsedPaths.value = next;
};

const readOnlyView = computed(() => {
  if (!parsedReadOnly.value.ok) {
    return { lines: [], totalLines: 0 };
  }
  const lines = [];
  const collapsed = collapsedPaths.value;
  let lineNo = 1;

  const walk = (val, key, path, depth, isLast, visible) => {
    const isArr = Array.isArray(val);
    const isObj = val !== null && typeof val === "object" && !isArr;

    if (!isArr && !isObj) {
      if (visible) {
        let valClass = "tok-number";
        let text;
        if (typeof val === "string") {
          valClass = "tok-string";
          text = JSON.stringify(val);
        } else if (typeof val === "boolean") {
          valClass = "tok-boolean";
          text = String(val);
        } else if (val === null) {
          valClass = "tok-null";
          text = "null";
        } else {
          text = String(val);
        }
        lines.push({
          id: path,
          lineNo,
          depth,
          key,
          kind: "primitive",
          valClass,
          text,
          comma: !isLast,
        });
      }
      lineNo += 1;
      return;
    }

    const entries = isArr ? val : Object.entries(val);
    const open = isArr ? "[" : "{";
    const close = isArr ? "]" : "}";

    if (entries.length === 0) {
      if (visible) {
        lines.push({
          id: path,
          lineNo,
          depth,
          key,
          kind: "empty",
          text: `${open}${close}`,
          comma: !isLast,
        });
      }
      lineNo += 1;
      return;
    }

    const startLine = lineNo;
    lineNo += 1;
    const isCollapsed = collapsed.has(path);

    if (visible && isCollapsed) {
      lines.push({
        id: path,
        lineNo: startLine,
        depth,
        key,
        kind: "collapsed",
        path,
        open,
        close,
        count: entries.length,
        comma: !isLast,
      });
    } else if (visible) {
      lines.push({
        id: path,
        lineNo: startLine,
        depth,
        key,
        kind: "open",
        path,
        open,
      });
    }

    const childVisible = visible && !isCollapsed;
    for (let i = 0; i < entries.length; i += 1) {
      const childIsLast = i === entries.length - 1;
      if (isArr) {
        walk(entries[i], null, `${path}[${i}]`, depth + 1, childIsLast, childVisible);
      } else {
        const [k, v] = entries[i];
        walk(v, k, `${path}.${JSON.stringify(k)}`, depth + 1, childIsLast, childVisible);
      }
    }

    const endLine = lineNo;
    lineNo += 1;
    if (visible && !isCollapsed) {
      lines.push({
        id: `${path}#end`,
        lineNo: endLine,
        depth,
        key: null,
        kind: "close",
        close,
        comma: !isLast,
      });
    }
  };

  walk(parsedReadOnly.value.value, null, "$", 0, true, true);
  return { lines, totalLines: lineNo - 1 };
});

const lineNoCh = computed(() => `${Math.max(2, String(readOnlyView.value.totalLines).length)}ch`);

const editorClass = computed(() => [
  "json-editor-n-viewer",
  {
    "jse-theme-dark": isDark.value,
  },
]);

watch(
  () => props.modelValue,
  (model) => {
    if (typeof model === "string") {
      try {
        const newObject = JSON.parse(model || '""');
        const newContent = JSON.stringify(newObject);
        if (content.value !== newContent) {
          object.value = newObject;
          content.value = newContent;
        }
        emit("update:hasError", false);
      } catch (_err) {
        object.value = model;
        content.value = model;
        emit("update:hasError", true);
      }
    } else {
      object.value = {};
      content.value = JSON.stringify({});
      emit("update:hasError", false);
    }
  },
  {
    immediate: true,
  }
);

const onChange = (updatedContent, _previousContent, { contentErrors }) => {
  if ((error.value = contentErrors)) return emit("update:hasError", true);
  const obj =
    updatedContent.json !== undefined
      ? updatedContent.json
      : JSON.parse(updatedContent.text);

  content.value = JSON.stringify(obj);
  emit("update:hasError", false);
  emit("update:modelValue", JSON.stringify(obj || {}, null, 2));
};

defineExpose({
  validate: () => {
    if (error.value) {
      throw error.value;
    }
  },
});
</script>

<style lang="scss">
.json-readonly-viewer {
  width: 100%;
  height: 100%;
  overflow: auto;
  -webkit-overflow-scrolling: touch;
  background: var(--tio-surface);
  color: var(--tio-text);

  .json-readonly-lines {
    padding: 8px 10px 10px 6px;
    font-family: var(--tio-mono);
    font-size: 12.5px;
    line-height: 1.6;
  }

  .json-line {
    display: flex;
    align-items: flex-start;
    min-height: 20px;
    border-radius: 3px;
  }

  .json-ln {
    flex: 0 0 auto;
    padding-right: 4px;
    text-align: right;
    color: var(--tio-muted);
    opacity: 0.45;
    font-size: 11px;
    line-height: 20px;
    font-variant-numeric: tabular-nums;
    user-select: none;
    -webkit-user-select: none;
  }

  .json-fold-btn {
    flex: 0 0 18px;
    width: 18px;
    height: 20px;
    display: inline-flex;
    align-items: center;
    justify-content: center;
    padding: 0;
    border: 0;
    background: transparent;
    color: var(--tio-muted);
    opacity: 0.72;
    cursor: pointer;
    user-select: none;
    -webkit-user-select: none;

    svg {
      transition: transform 0.14s ease;
    }

    &.is-collapsed svg {
      transform: rotate(-90deg);
    }

    &:hover {
      color: var(--tio-text-strong);
      opacity: 1;
    }
  }

  .json-fold-spacer {
    flex: 0 0 18px;
    width: 18px;
  }

  .json-content {
    flex: 1;
    min-width: 0;
    white-space: pre-wrap;
    word-break: break-word;
    user-select: text;
    -webkit-user-select: text;
  }

  .json-key-btn {
    display: inline;
    padding: 0;
    border: 0;
    background: transparent;
    font: inherit;
    cursor: pointer;
  }

  .json-collapsed-pill {
    display: inline-flex;
    align-items: center;
    padding: 0 5px;
    border: 1px solid var(--tio-border);
    border-radius: 4px;
    background: var(--tio-surface-soft);
    color: var(--tio-muted);
    font: inherit;
    font-size: 11.5px;
    line-height: 1.45;
    cursor: pointer;
    user-select: none;
    -webkit-user-select: none;
  }

  .json-readonly-code {
    margin: 0;
    padding: 12px 14px;
    font-family: var(--tio-mono);
    font-size: 12.5px;
    line-height: 1.55;
    white-space: pre-wrap;
    word-break: break-word;
    user-select: text;
    -webkit-user-select: text;
  }

  .tok-key {
    color: #5b5796;
  }

  .tok-string {
    color: #15803d;
  }

  .tok-number {
    color: #b45309;
  }

  .tok-boolean {
    color: #2563eb;
  }

  .tok-null {
    color: #626965;
  }

  .tok-punct {
    color: var(--tio-muted);
  }

  &.is-dark {
    .tok-key {
      color: #a5b4fc;
    }

    .tok-string {
      color: #86efac;
    }

    .tok-number {
      color: #fbbf24;
    }

    .tok-boolean {
      color: #60a5fa;
    }

    .tok-null {
      color: #94a3b8;
    }
  }

  @media (max-width: 640px) {
    .json-readonly-lines {
      padding: 8px 8px 10px 4px;
      font-size: 12px;
    }

    .json-readonly-code {
      padding: 10px;
      font-size: 12px;
    }
  }
}

.json-editor-n-viewer {
  position: relative;
  width: 100%;
  height: 100%;

  .jse-main {
    border-radius: 4px;
    .jse-text-mode,
    .jse-tree-mode {
      border-radius: 4px;
      .jse-contents {
        border-radius: 4px;
      }
    }
  }
  &.jse-theme-dark {
    .jse-main {
      border-radius: 4px;
      overflow: hidden;
    }
  }
}
</style>
