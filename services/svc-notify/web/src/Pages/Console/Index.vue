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

      <div class="pf-card my-4 flex flex-wrap gap-4 items-center">
        <div><span class="pf-muted">Outbox 总计：</span><strong>{{ stats.total || 0 }}</strong></div>
        <div><span class="pf-muted">待发送 (pending)：</span><strong>{{ stats.pending || 0 }}</strong></div>
        <div><span class="pf-muted">已送达 (sent)：</span><strong>{{ stats.sent || 0 }}</strong></div>
        <div><span class="pf-muted">发送失败 (failed)：</span><strong>{{ stats.failed || 0 }}</strong></div>
      </div>

      <div class="pf-card flex flex-col gap-3">
        <div class="pf-toolbar">
          <div class="pf-field w-48">
            <select :value="currentStatus" @change="e => filterByStatus(e.target.value)">
              <option value="">全部状态</option>
              <option value="pending">pending（待发送）</option>
              <option value="sent">sent（已送达）</option>
              <option value="failed">failed（发送失败）</option>
            </select>
          </div>
        </div>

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
              <td>{{ m.id }}</td>
              <td>{{ m.channel }}</td>
              <td class="max-w-56 truncate" :title="m.recipient">{{ m.recipient }}</td>
              <td class="max-w-48 truncate" :title="m.subject">{{ m.subject || "-" }}</td>
              <td>
                <span class="pf-dot" :data-tone="statusTone(m.status)">{{ m.status }}</span>
              </td>
              <td>{{ m.attempts }}</td>
              <td class="max-w-56 truncate" :title="m.lastError">{{ m.lastError || "-" }}</td>
              <td>{{ m.createdBy || "-" }}</td>
              <td>{{ m.createdAt }}</td>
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
</template>
