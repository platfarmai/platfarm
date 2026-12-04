<script setup>
import { ref, computed, watch } from "vue";
import { router } from "@inertiajs/vue3";
import { formatAbs, formatNum } from "../utils.js";

const props = defineProps({
  usage: { type: Object, default: () => ({ byKey: [], byModel: [], recent: [] }) },
  days: { type: Number, default: 7 },
});

const DAYS = [7, 30, 90];
const selectedDays = ref(props.days || 7);

watch(
  () => props.days,
  (next) => {
    if (next) selectedDays.value = next;
  }
);

const byKey = computed(() => props.usage?.byKey || []);
const byModel = computed(() => props.usage?.byModel || []);
const recent = computed(() => props.usage?.recent || []);

function onChangeDays() {
  router.get(
    "/api/ai/console",
    { tab: "usage", days: selectedDays.value },
    {
      preserveState: true,
      preserveScroll: true,
      only: ["usage", "days", "tab"],
    }
  );
}

function refresh() {
  router.reload({ only: ["usage"] });
}

function statusTone(s) {
  return Number(s) === 200 ? "ok" : "danger";
}
</script>

<template>
  <div>
    <div class="pf-toolbar mb-4">
      <div class="pf-field">
        <select v-model.number="selectedDays" aria-label="统计天数" @change="onChangeDays">
          <option v-for="d in DAYS" :key="d" :value="d">近 {{ d }} 天</option>
        </select>
      </div>
      <pf-button variant="default" size="sm" @click="refresh">刷新</pf-button>
    </div>

    <section class="pf-card mb-4">
      <h3 class="m-0 mb-3 text-[16px] font-semibold">按 Key</h3>
      <pf-empty v-if="!byKey.length">该时间范围内无调用。</pf-empty>
      <table v-else class="pf-table">
        <thead>
          <tr>
            <th>Key</th>
            <th>调用</th>
            <th>Input Tokens</th>
            <th>Output Tokens</th>
            <th>错误</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="(row, i) in byKey" :key="i">
            <td>{{ row.key }}</td>
            <td>{{ formatNum(row.calls) }}</td>
            <td>{{ formatNum(row.inputTokens) }}</td>
            <td>{{ formatNum(row.outputTokens) }}</td>
            <td :class="{ 'ai-err': row.errors > 0 }">{{ formatNum(row.errors) }}</td>
          </tr>
        </tbody>
      </table>
    </section>

    <section class="pf-card mb-4">
      <h3 class="m-0 mb-3 text-[16px] font-semibold">按模型</h3>
      <pf-empty v-if="!byModel.length">该时间范围内无模型用量。</pf-empty>
      <table v-else class="pf-table">
        <thead>
          <tr>
            <th>模型</th>
            <th>调用</th>
            <th>Input Tokens</th>
            <th>Output Tokens</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="(row, i) in byModel" :key="i">
            <td class="ai-mono">{{ row.model }}</td>
            <td>{{ formatNum(row.calls) }}</td>
            <td>{{ formatNum(row.inputTokens) }}</td>
            <td>{{ formatNum(row.outputTokens) }}</td>
          </tr>
        </tbody>
      </table>
    </section>

    <section class="pf-card">
      <h3 class="m-0 mb-3 text-[16px] font-semibold">最近调用</h3>
      <pf-empty v-if="!recent.length">暂无调用记录。</pf-empty>
      <table v-else class="pf-table">
        <thead>
          <tr>
            <th>时间</th>
            <th>Key</th>
            <th>模型</th>
            <th>Tokens</th>
            <th>状态</th>
            <th>延迟</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="(row, i) in recent" :key="i">
            <td class="pf-muted whitespace-nowrap">{{ formatAbs(row.createdAt) }}</td>
            <td>{{ row.keyName || "—" }}</td>
            <td class="ai-mono">{{ row.model || row.alias || "—" }}</td>
            <td>{{ formatNum(row.inputTokens) }} / {{ formatNum(row.outputTokens) }}</td>
            <td>
              <pf-badge :tone="statusTone(row.status)">{{ row.status }}</pf-badge>
            </td>
            <td>{{ formatNum(row.latencyMs) }} ms</td>
          </tr>
        </tbody>
      </table>
    </section>
  </div>
</template>
