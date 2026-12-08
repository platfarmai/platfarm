<script setup>
import { ref, computed, watch } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({ authenticated: false, isAdmin: false }) },
  events: { type: Array, default: () => [] },
  filters: { type: Object, default: () => ({ service: "", action: "", actor: "", q: "" }) },
  flash: { type: Object, default: () => ({}) },
  errors: { type: Object, default: () => ({}) },
});

const consoleBase = "/api/audit/console";
const fService = ref(props.filters?.service || "");
const fAction = ref(props.filters?.action || "");
const fActor = ref(props.filters?.actor || "");
const fQ = ref(props.filters?.q || "");

watch(
  () => props.filters,
  (next) => {
    fService.value = next?.service || "";
    fAction.value = next?.action || "";
    fActor.value = next?.actor || "";
    fQ.value = next?.q || "";
  }
);

const isAdmin = computed(() => !!props.auth?.isAdmin);
const isAuthenticated = computed(() => !!props.auth?.authenticated);
const distinctServices = computed(() => new Set(props.events.map((e) => e.service).filter(Boolean)).size);
const distinctActors = computed(() => new Set(props.events.map((e) => e.actor).filter(Boolean)).size);

function formatTime(iso) {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return String(iso);
  const pad = (n) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

function refresh() {
  router.reload({ only: ["events", "auth"] });
}

function applyFilter() {
  const query = {};
  if (fService.value.trim()) query.service = fService.value.trim();
  if (fAction.value.trim()) query.action = fAction.value.trim();
  if (fActor.value.trim()) query.actor = fActor.value.trim();
  if (fQ.value.trim()) query.q = fQ.value.trim();
  router.get(consoleBase, query, {
    preserveState: true,
    preserveScroll: true,
    only: ["events", "filters"],
  });
}

function resetFilter() {
  fService.value = "";
  fAction.value = "";
  fActor.value = "";
  fQ.value = "";
  router.get(consoleBase, {}, {
    preserveState: true,
    preserveScroll: true,
    only: ["events", "filters"],
  });
}
</script>

<template>
  <div>
    <pf-topbar title="全集群合规审计账本">
      <pf-badge tone="ok" class="mr-2">Append-Only 不可篡改</pf-badge>
      <span v-if="auth?.username" class="pf-muted text-[13px] mr-2">
        {{ auth.username }}
        <pf-badge v-if="isAdmin" tone="info">admin</pf-badge>
      </span>
      <pf-theme-toggle></pf-theme-toggle>
      <pf-button variant="default" size="sm" @click="refresh">刷新</pf-button>
    </pf-topbar>

    <div class="pf-container">
      <div v-if="!isAuthenticated" class="pf-card">
        <p class="m-0 mb-2 font-semibold">未检测到平台登录态</p>
        <p class="pf-muted m-0">请先在平台控制台（/platform/console/）登录后访问合规审计中心。</p>
      </div>

      <template v-else>
        <pf-alert v-if="!isAdmin" tone="info">
          当前账号非平台管理员，仅展示与您本人关联的操作记录。
        </pf-alert>

        <!-- 多列 KPI 概览 -->
        <div class="pf-kpi-grid">
          <div class="pf-kpi">
            <div class="pf-kpi-label">当前命中事件</div>
            <div class="pf-kpi-value">{{ events.length }}</div>
          </div>
          <div class="pf-kpi">
            <div class="pf-kpi-label">涉及来源服务</div>
            <div class="pf-kpi-value">{{ distinctServices }}</div>
          </div>
          <div class="pf-kpi">
            <div class="pf-kpi-label">活跃操作主体</div>
            <div class="pf-kpi-value">{{ distinctActors }}</div>
          </div>
          <div class="pf-kpi">
            <div class="pf-kpi-label">合规存储模式</div>
            <div class="mt-1"><pf-badge tone="ok">Append-Only</pf-badge></div>
          </div>
        </div>

        <div class="pf-card flex flex-col gap-3">
          <div class="pf-toolbar flex-wrap gap-2">
            <input v-if="isAdmin" v-model="fService" class="w-40" placeholder="服务 (如 console)" @keyup.enter="applyFilter" />
            <input v-model="fAction" class="w-40" placeholder="动作 (如 install)" @keyup.enter="applyFilter" />
            <input v-if="isAdmin" v-model="fActor" class="w-36" placeholder="操作人" @keyup.enter="applyFilter" />
            <input v-model="fQ" class="w-56" placeholder="检索目标/详情关键词" @keyup.enter="applyFilter" />
            <pf-button variant="default" size="sm" @click="applyFilter">查询</pf-button>
            <pf-button v-if="fService || fAction || fActor || fQ" variant="ghost" size="sm" @click="resetFilter">重置</pf-button>
            <span class="pf-muted ml-auto text-[13px]">最近 {{ events.length }} 条</span>
          </div>

          <div class="pf-table-scroll">
            <table class="pf-table">
              <thead>
                <tr>
                  <th>ID</th>
                  <th>时间</th>
                  <th>来源服务</th>
                  <th>操作主体</th>
                  <th>动作</th>
                  <th>目标资源</th>
                  <th>详情 / IP</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="ev in events" :key="ev.id">
                  <td class="pf-muted">#{{ ev.id }}</td>
                  <td class="pf-muted whitespace-nowrap">{{ formatTime(ev.createdAt) }}</td>
                  <td><span class="pf-code">{{ ev.service }}</span></td>
                  <td>{{ ev.actor || "—" }}</td>
                  <td><pf-badge tone="info">{{ ev.action }}</pf-badge></td>
                  <td><span class="pf-code">{{ ev.target || "—" }}</span></td>
                  <td class="pf-muted text-[12px]">
                    <span v-if="ev.detail">{{ ev.detail }} · </span>{{ ev.ip || "—" }}
                  </td>
                </tr>
                <tr v-if="!events.length">
                  <td colspan="7"><span class="pf-muted">（暂无匹配的审计事件）</span></td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>
      </template>
    </div>
  </div>
</template>
