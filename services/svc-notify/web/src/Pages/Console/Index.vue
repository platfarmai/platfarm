<script setup>
import { computed, ref } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  outbox: { type: Array, default: () => [] },
  filters: { type: Object, default: () => ({ status: "" }) },
  stats: { type: Object, default: () => ({ total: 0, pending: 0, sent: 0, failed: 0 }) },
  flash: { type: Object, default: () => ({}) },
  errors: { type: Object, default: () => ({}) },
});

const busyId = ref(null);
const currentStatus = computed(() => props.filters?.status || "");

function filterByStatus(status) {
  const query = status ? { status } : {};
  router.get("/api/notify/console", query, { preserveState: true, replace: true });
}

function reloadOutbox() {
  router.reload({ only: ["outbox", "stats", "flash"] });
}

function retryNotification(item) {
  busyId.value = item.id;
  router.post(
    "/api/notify/console/retry",
    { id: item.id, status: currentStatus.value },
    { preserveScroll: true, onFinish: () => (busyId.value = null) }
  );
}

function statusTone(st) {
  switch (st) {
    case "sent":
      return "ok";
    case "failed":
      return "danger";
    case "pending":
      return "warn";
    default:
      return "muted";
  }
}
</script>

<template>
  <div>
    <pf-topbar title="PlatFarm 消息通知">
      <pf-theme-toggle></pf-theme-toggle>
      <pf-button variant="default" size="sm" @click="reloadOutbox">刷新</pf-button>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="flash?.success" tone="ok">{{ flash.success }}</pf-alert>
      <pf-alert v-if="flash?.error" tone="danger">{{ flash.error }}</pf-alert>

      <!-- 多列 KPI 概览 -->
      <div class="pf-kpi-grid">
        <div class="pf-kpi">
          <div class="pf-kpi-label">Outbox 总计</div>
          <div class="pf-kpi-value">{{ stats.total || 0 }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">待发送 (pending)</div>
          <div class="pf-kpi-value text-amber-600">{{ stats.pending || 0 }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">已送达 (sent)</div>
          <div class="pf-kpi-value text-emerald-600">{{ stats.sent || 0 }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">发送失败 (failed)</div>
          <div class="pf-kpi-value text-rose-600">{{ stats.failed || 0 }}</div>
        </div>
      </div>

      <!-- 状态 Tab 切换 -->
      <div class="pf-tabs" role="tablist">
        <button type="button" class="pf-tab" :class="{ 'is-active': currentStatus === '' }" @click="filterByStatus('')">
          全部消息 ({{ stats.total || 0 }})
        </button>
        <button type="button" class="pf-tab" :class="{ 'is-active': currentStatus === 'pending' }" @click="filterByStatus('pending')">
          待发送 ({{ stats.pending || 0 }})
        </button>
        <button type="button" class="pf-tab" :class="{ 'is-active': currentStatus === 'sent' }" @click="filterByStatus('sent')">
          已送达 ({{ stats.sent || 0 }})
        </button>
        <button type="button" class="pf-tab" :class="{ 'is-active': currentStatus === 'failed' }" @click="filterByStatus('failed')">
          发送失败 ({{ stats.failed || 0 }})
        </button>
      </div>

      <!-- 一屏限高滚动表格 -->
      <div class="pf-card flex flex-col gap-3">
        <div class="pf-table-scroll">
          <table class="pf-table">
            <thead>
              <tr>
                <th>ID</th>
                <th>通道</th>
                <th>接收方</th>
                <th>主题</th>
                <th>状态</th>
                <th>尝试次数</th>
                <th>最近错误</th>
                <th>发起方</th>
                <th>创建时间</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="m in outbox" :key="m.id">
                <td class="pf-muted">#{{ m.id }}</td>
                <td><pf-badge>{{ m.channel }}</pf-badge></td>
                <td class="max-w-56 truncate" :title="m.recipient">{{ m.recipient }}</td>
                <td class="max-w-48 truncate" :title="m.subject">{{ m.subject || "-" }}</td>
                <td>
                  <span class="pf-dot" :data-tone="statusTone(m.status)">{{ m.status }}</span>
                </td>
                <td>{{ m.attempts }}</td>
                <td class="max-w-56 truncate pf-muted" :title="m.lastError">{{ m.lastError || "-" }}</td>
                <td>{{ m.createdBy || "-" }}</td>
                <td class="pf-muted whitespace-nowrap">{{ m.createdAt }}</td>
                <td class="whitespace-nowrap">
                  <pf-button
                    v-if="m.status === 'failed'"
                    variant="primary"
                    size="sm"
                    :disabled="busyId === m.id"
                    @click="retryNotification(m)"
                  >重发</pf-button>
                </td>
              </tr>
              <tr v-if="!outbox.length">
                <td colspan="10"><span class="pf-muted">（暂无匹配的通知记录）</span></td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
    </div>
  </div>
</template>
