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

      <div class="pf-card my-4 flex flex-wrap gap-4 items-center">
        <div><span class="pf-muted">全部任务：</span><strong>{{ stats.total || 0 }}</strong></div>
        <div><span class="pf-muted">待执行 (pending)：</span><strong>{{ stats.pending || 0 }}</strong></div>
        <div><span class="pf-muted">已完成 (done)：</span><strong>{{ stats.done || 0 }}</strong></div>
        <div><span class="pf-muted">死信 (dead)：</span><strong>{{ stats.dead || 0 }}</strong></div>
        <div><span class="pf-muted">已取消 (canceled)：</span><strong>{{ stats.canceled || 0 }}</strong></div>
        <div><span class="pf-muted">定时计划：</span><strong>{{ stats.schedules || 0 }}</strong></div>
      </div>

      <div class="pf-card flex flex-col gap-3">
        <div class="pf-toolbar">
          <div class="pf-field w-48">
            <select :value="currentStatus" @change="e => filterByStatus(e.target.value)">
              <option value="">全部状态</option>
              <option value="pending">pending（待执行）</option>
              <option value="done">done（已完成）</option>
              <option value="dead">dead（死信）</option>
              <option value="canceled">canceled（已取消）</option>
            </select>
          </div>
        </div>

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
              <td>{{ j.id }}</td>
              <td>{{ j.type }}</td>
              <td class="max-w-64 truncate" :title="j.webhook">{{ j.webhook }}</td>
              <td>
                <span class="pf-dot" :data-tone="statusTone(j.status)">{{ j.status }}</span>
              </td>
              <td>{{ j.attempts }} / {{ j.maxAttempts }}</td>
              <td class="max-w-56 truncate" :title="j.lastError">{{ j.lastError || "-" }}</td>
              <td>{{ j.createdBy || "-" }}</td>
              <td>{{ j.createdAt }}</td>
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
  </div>
</template>
