<template>
  <div class="chart-card">
    <div class="chart-head">
      <span>{{ title }}</span>
      <span class="chart-unit">{{ unitLabel }}</span>
    </div>
    <div class="chart-body">
      <div class="axis-y">
        <span>{{ axis.max }}</span>
        <span>{{ axis.mid }}</span>
        <span>0</span>
      </div>
      <div
        class="chart-wrap"
        @pointermove="onMove"
        @pointerleave="hoverIndex = null"
      >
        <svg class="chart" viewBox="0 0 600 100" preserveAspectRatio="none" role="img">
          <line v-for="y in grid" :key="y" x1="0" :y1="y" x2="600" :y2="y" class="grid-line" />
          <template v-for="(set, si) in chartSets" :key="si">
            <polyline
              v-for="(seg, i) in set.segments"
              :key="`s${si}-${i}`"
              :points="seg"
              class="chart-line"
              :stroke="series[si].color"
            />
            <circle
              v-for="(pt, i) in set.singlePoints"
              :key="`p${si}-${i}`"
              :cx="pt[0]"
              :cy="pt[1]"
              r="1.6"
              :fill="series[si].color"
            />
          </template>
          <line v-if="hoverX !== null" :x1="hoverX" y1="4" :x2="hoverX" y2="96" class="crosshair" />
          <template v-if="hoverIndex !== null">
            <template v-for="(row, si) in hoverRows" :key="`h${si}`">
              <circle v-if="row.y !== null" :cx="hoverX" :cy="row.y" r="2.5" :fill="series[si].color" />
            </template>
          </template>
        </svg>
        <div class="axis-x"><span>{{ startLabel }}</span><span>{{ endLabel }}</span></div>
        <div v-if="hoverIndex !== null" class="chart-tip" :style="tipStyle">
          <div class="tip-time">{{ hoverTime }}</div>
          <div v-for="row in hoverRows" :key="row.label" class="tip-row">
            <span class="tip-key" :style="{ background: row.color }" />{{ row.label }}: {{ row.value }}
          </div>
        </div>
      </div>
    </div>
  </div>
</template>

<script setup>
import { computed, ref } from "vue";
import dayjs from "dayjs";
import { useI18n } from "vue-i18n";

const { t } = useI18n();

const props = defineProps({
  title: { type: String, required: true },
  unit: { type: String, default: "msg" }, // msg | byte | count
  series: { type: Array, required: true }, // [{ key, label, color }]
  points: { type: Array, default: () => [] },
});

const PLOT_TOP = 4;
const PLOT_BOTTOM = 96;
const grid = [PLOT_TOP, (PLOT_TOP + PLOT_BOTTOM) / 2, PLOT_BOTTOM];
const hoverIndex = ref(null);

const max = computed(() => {
  let m = 0;
  for (const p of props.points) {
    for (const s of props.series) {
      const v = p[s.key];
      if (v != null && v > m) m = v;
    }
  }
  return Math.max(1, m);
});

const scale = computed(() => {
  const v = max.value;
  if (props.unit === "byte") {
    if (v >= 1024 * 1024) return { div: 1024 * 1024, label: "MB/s" };
    if (v >= 1024) return { div: 1024, label: "KB/s" };
    return { div: 1, label: "B/s" };
  }
  if (props.unit === "count") return { div: 1, label: t("chart.messages") };
  return { div: 1, label: "msg/s" };
});

const unitLabel = computed(() => scale.value.label);
const axisNum = (v) => (v >= 10 ? Math.round(v).toLocaleString() : v.toFixed(1));
const axis = computed(() => ({
  max: axisNum(max.value / scale.value.div),
  mid: axisNum(max.value / scale.value.div / 2),
}));

const chartSets = computed(() => {
  const step = props.points.length > 1 ? 600 / (props.points.length - 1) : 600;
  const y = (v) => PLOT_BOTTOM - (v / max.value) * (PLOT_BOTTOM - PLOT_TOP);
  return props.series.map((s) => {
    const segments = [];
    const singlePoints = [];
    let current = [];
    const flush = () => {
      if (current.length === 1) singlePoints.push(current[0]);
      else if (current.length > 1) segments.push(current.map((p) => p.join(",")).join(" "));
      current = [];
    };
    props.points.forEach((p, i) => {
      const v = p[s.key];
      if (v == null) {
        flush();
        return;
      }
      current.push([Number((i * step).toFixed(2)), Number(y(v).toFixed(2))]);
    });
    flush();
    return { segments, singlePoints };
  });
});

const startLabel = computed(() => {
  const t = props.points[0]?.time;
  return t ? dayjs(t).format("HH:mm:ss") : "-";
});
const endLabel = computed(() => {
  const t = props.points[props.points.length - 1]?.time;
  return t ? dayjs(t).format("HH:mm:ss") : "-";
});

const hoverX = computed(() => {
  if (hoverIndex.value === null || props.points.length < 2) return null;
  return (hoverIndex.value * 600) / (props.points.length - 1);
});
const hoverTime = computed(() => {
  const p = props.points[hoverIndex.value];
  return p ? dayjs(p.time).format("HH:mm:ss") : "";
});
const hoverRows = computed(() => {
  const p = props.points[hoverIndex.value];
  if (!p) return [];
  return props.series.map((s) => {
    const v = p[s.key];
    if (v == null) return { label: s.label, color: s.color, y: null, value: "-" };
    const value =
      props.unit === "byte"
        ? `${(v / scale.value.div).toFixed(v / scale.value.div >= 10 ? 0 : 1)} ${scale.value.label}`
        : props.unit === "count"
          ? `${Number(v).toLocaleString()} ${t("chart.messages")}`
          : `${Number(v).toLocaleString(undefined, { maximumFractionDigits: 1 })} msg/s`;
    const y = PLOT_BOTTOM - (v / max.value) * (PLOT_BOTTOM - PLOT_TOP);
    return { label: s.label, color: s.color, y, value };
  });
});

const onMove = (event) => {
  if (props.points.length === 0) return;
  const rect = event.currentTarget.getBoundingClientRect();
  const ratio = Math.min(1, Math.max(0, (event.clientX - rect.left) / rect.width));
  hoverIndex.value = Math.round(ratio * (props.points.length - 1));
};

const tipStyle = computed(() => {
  const xPct = ((hoverX.value ?? 0) / 600) * 100;
  return {
    left: `${xPct}%`,
    transform: xPct > 82 ? "translateX(-100%)" : xPct < 18 ? "translateX(0)" : "translateX(-50%)",
  };
});
</script>

<style scoped lang="scss">
.chart-card {
  background: var(--el-bg-color);
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 8px;
  padding: 12px 16px 8px;
}

.chart-head {
  display: flex;
  justify-content: space-between;
  font-size: 13px;
  margin-bottom: 6px;
}

.chart-unit {
  color: var(--el-text-color-secondary);
}

.chart-body {
  display: flex;
  gap: 6px;
}

.axis-y {
  width: 48px;
  height: 140px;
  display: flex;
  flex-direction: column;
  justify-content: space-between;
  align-items: flex-end;
  padding: 2px 0 8px;
  font-size: 10px;
  color: var(--el-text-color-secondary);
}

.chart-wrap {
  position: relative;
  flex: 1;
  min-width: 0;
  touch-action: pan-y;
}

.chart {
  display: block;
  width: 100%;
  height: 140px;
}

.axis-x {
  display: flex;
  justify-content: space-between;
  margin-top: 2px;
  font-size: 10px;
  color: var(--el-text-color-secondary);
}

.crosshair {
  stroke: var(--el-text-color-secondary);
  stroke-width: 0.6;
  stroke-dasharray: 3 3;
}

.chart-tip {
  position: absolute;
  top: 2px;
  padding: 4px 8px;
  background: var(--el-bg-color-overlay);
  border: 1px solid var(--el-border-color-light);
  border-radius: 4px;
  box-shadow: var(--el-box-shadow-light);
  font-size: 11px;
  pointer-events: none;
  white-space: nowrap;
  z-index: 10;
}

.tip-time {
  color: var(--el-text-color-secondary);
}

.tip-row {
  display: flex;
  align-items: center;
  gap: 4px;
}

.tip-key {
  width: 8px;
  height: 8px;
  border-radius: 50%;
  display: inline-block;
}

.chart-line {
  fill: none;
  stroke-width: 1.4;
  vector-effect: non-scaling-stroke;
}

.grid-line {
  stroke: var(--el-border-color-lighter);
  stroke-width: 0.6;
}

@media (max-width: 640px) {
  .axis-y {
    width: 36px;
    height: 110px;
  }
  .chart {
    height: 110px;
  }
}
</style>
