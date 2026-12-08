<script setup>
import { computed, ref } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  jobs: { type: Array, default: () => [] },
  schedules: { type: Array, default: () => [] },
  filters: { type: Object, default: () => ({ status: "" }) },
  stats: { type: Object, default: () => ({ total: 0, pending: 0, done: 0, dead: 0, canceled: 0, schedules: 0 }) },
  flash: { type: Object, default: () => ({}) },
  errors: { type: Object, default: () => ({}) },
});

const tab = ref("jobs");
const busyId = ref(null);
const currentStatus = computed(() => props.filters?.status || "");

function filterByStatus(status) {
  const query = status ? { status } : {};
  router.get("/api/jobs/console", query, { preserveState: true, replace: true });
}

function reloadList() {
  router.reload({ only: ["jobs", "schedules", "stats", "flash"] });
}

function retryJob(job) {
  busyId.value = job.id;
  router.post(
    "/api/jobs/console/retry",
    { id: job.id, status: currentStatus.value },
    { preserveScroll: true, onFinish: () => (busyId.value = null) }
  );
}

function cancelJob(job) {
  busyId.value = job.id;
  router.post(
    "/api/jobs/console/cancel",
    { id: job.id, status: currentStatus.value },
    { preserveScroll: true, onFinish: () => (busyId.value = null) }
  );
}

function statusTone(st) {
  switch (st) {
    case "done":
      return "ok";
    case "dead":
    case "failed":
      return "danger";
    case "pending":
    case "running":
      return "warn";
    default:
      return "muted";
  }
}
</script>

<template>
  <div>
    <pf-topbar title="PlatFarm 任务调度">
      <pf-theme-toggle></pf-theme-toggle>
      <pf-button variant="default" size="sm" @click="reloadList">刷新</pf-button>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="flash?.success" tone="ok">{{ flash.success }}</pf-alert>
      <pf-alert v-if="flash?.error" tone="danger">{{ flash.error }}</pf-alert>

      <!-- 多列 KPI 概览 -->
      <div class="pf-kpi-grid">
        <div class="pf-kpi">
          <div class="pf-kpi-label">全部任务</div>
          <div class="pf-kpi-value">{{ stats.total || 0 }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">待执行 (pending)</div>
          <div class="pf-kpi-value text-amber-600">{{ stats.pending || 0 }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">已完成 (done)</div>
          <div class="pf-kpi-value text-emerald-600">{{ stats.done || 0 }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">死信 / 已取消</div>
          <div class="pf-kpi-value text-rose-600">{{ stats.dead || 0 }} / {{ stats.canceled || 0 }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">Cron 定时计划</div>
          <div class="pf-kpi-value text-blue-600">{{ stats.schedules || schedules.length || 0 }}</div>
        </div>
      </div>

      <!-- 主 Tab 切换 -->
      <div class="pf-tabs" role="tablist">
        <button type="button" class="pf-tab" :class="{ 'is-active': tab === 'jobs' }" @click="tab = 'jobs'">
          异步任务队列 ({{ jobs.length }})
        </button>
        <button type="button" class="pf-tab" :class="{ 'is-active': tab === 'schedules' }" @click="tab = 'schedules'">
          定时计划 ({{ schedules.length }})
        </button>
      </div>

      <!-- Tab 1: 异步任务队列 -->
      <div v-if="tab === 'jobs'" class="pf-card flex flex-col gap-3">
        <div class="pf-toolbar">
          <select class="w-48" :value="currentStatus" @change="e => filterByStatus(e.target.value)">
            <option value="">全部状态</option>
            <option value="pending">pending（待执行）</option>
            <option value="done">done（已完成）</option>
            <option value="dead">dead（死信）</option>
            <option value="canceled">canceled（已取消）</option>
          </select>
          <span class="pf-muted ml-auto text-[13px]">展示 {{ jobs.length }} 条</span>
        </div>

        <div class="pf-table-scroll">
          <table class="pf-table">
            <thead>
              <tr>
                <th>ID</th>
                <th>类型</th>
                <th>Webhook</th>
                <th>状态</th>
                <th>尝试次数</th>
                <th>最近错误</th>
                <th>发起方</th>
                <th>创建时间</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="j in jobs" :key="j.id">
                <td class="pf-muted">#{{ j.id }}</td>
                <td class="font-medium">{{ j.type }}</td>
                <td class="max-w-64 truncate" :title="j.webhook">{{ j.webhook }}</td>
                <td>
                  <span class="pf-dot" :data-tone="statusTone(j.status)">{{ j.status }}</span>
                </td>
                <td>{{ j.attempts }} / {{ j.maxAttempts }}</td>
                <td class="max-w-56 truncate pf-muted" :title="j.lastError">{{ j.lastError || "-" }}</td>
                <td>{{ j.createdBy || "-" }}</td>
                <td class="pf-muted whitespace-nowrap">{{ j.createdAt }}</td>
                <td class="whitespace-nowrap space-x-1.5">
                  <pf-button
                    v-if="j.status === 'dead' || j.status === 'failed' || j.status === 'canceled'"
                    variant="primary"
                    size="sm"
                    :disabled="busyId === j.id"
                    @click="retryJob(j)"
                  >重试</pf-button>
                  <pf-button
                    v-if="j.status === 'pending'"
                    variant="danger"
                    size="sm"
                    :disabled="busyId === j.id"
                    @click="cancelJob(j)"
                  >取消</pf-button>
                </td>
              </tr>
              <tr v-if="!jobs.length">
                <td colspan="9"><span class="pf-muted">（暂无匹配的任务记录）</span></td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- Tab 2: 定时计划 -->
      <div v-if="tab === 'schedules'" class="pf-card flex flex-col gap-3">
        <div class="flex items-center justify-between">
          <h3 class="m-0 text-[15px] font-semibold">分布式 Cron 定时计划</h3>
          <span class="pf-muted text-[13px]">共 {{ schedules.length }} 项</span>
        </div>
        <div class="pf-table-scroll">
          <table class="pf-table">
            <thead>
              <tr>
                <th>ID</th>
                <th>名称 / 类型</th>
                <th>Cron 表达式</th>
                <th>目标 Webhook</th>
                <th>状态</th>
                <th>下次执行</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="sc in schedules" :key="sc.id">
                <td class="pf-muted">#{{ sc.id }}</td>
                <td class="font-medium">{{ sc.name || sc.type }}</td>
                <td><span class="pf-code">{{ sc.cron || sc.cronExpr || "-" }}</span></td>
                <td class="max-w-64 truncate" :title="sc.webhook">{{ sc.webhook || "-" }}</td>
                <td><pf-badge :tone="sc.enabled === false ? 'default' : 'ok'">{{ sc.enabled === false ? "停用" : "启用" }}</pf-badge></td>
                <td class="pf-muted whitespace-nowrap">{{ sc.nextRunAt || "-" }}</td>
              </tr>
              <tr v-if="!schedules.length">
                <td colspan="6"><span class="pf-muted">（暂无定时调度计划）</span></td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
    </div>
  </div>
</template>
