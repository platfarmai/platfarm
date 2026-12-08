<script setup>
import { ref, computed, watch } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({ authenticated: false, isAdmin: false }) },
  grants: { type: Array, default: () => [] },
  filters: { type: Object, default: () => ({ service: "", role: "" }) },
  flash: { type: Object, default: () => ({}) },
  errors: { type: Object, default: () => ({}) },
});

const consoleBase = "/api/grants/console";
const tab = ref("list");
const saving = ref(false);
const localErr = ref("");

const filterService = ref(props.filters?.service || "");
const filterRole = ref(props.filters?.role || "");
watch(
  () => props.filters,
  (next) => {
    filterService.value = next?.service || "";
    filterRole.value = next?.role || "";
  }
);

const form = ref({
  service: "",
  role: "",
  userId: "",
});

const isAdmin = computed(() => !!props.auth?.isAdmin);
const isAuthenticated = computed(() => !!props.auth?.authenticated);
const serviceCount = computed(() => new Set(props.grants.map((g) => g.serviceId)).size);
const roleCount = computed(() => new Set(props.grants.map((g) => g.role)).size);
const flashSuccess = computed(() => props.flash?.success || "");
const flashError = computed(() => localErr.value || props.flash?.error || "");

function formatTime(iso) {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return String(iso);
  const pad = (n) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

function refresh() {
  router.reload({ only: ["grants", "auth"] });
}

function applyFilter() {
  const query = {};
  if (filterService.value.trim()) query.service = filterService.value.trim();
  if (filterRole.value.trim()) query.role = filterRole.value.trim();
  router.get(consoleBase, query, {
    preserveState: true,
    preserveScroll: true,
    only: ["grants", "filters"],
  });
}

function resetFilter() {
  filterService.value = "";
  filterRole.value = "";
  router.get(consoleBase, {}, {
    preserveState: true,
    preserveScroll: true,
    only: ["grants", "filters"],
  });
}

function submitGrant() {
  localErr.value = "";
  const svc = form.value.service.trim();
  const role = form.value.role.trim();
  const uid = Number(form.value.userId);
  if (!svc || !role || !Number.isInteger(uid) || uid <= 0) {
    localErr.value = "请填写合法的服务 ID、角色名和正整数用户 ID";
    return;
  }
  saving.value = true;
  router.post(
    `${consoleBase}/grant`,
    { service: svc, role, userId: uid },
    {
      preserveScroll: true,
      onSuccess: () => {
        form.value = { service: svc, role: "", userId: "" };
        tab.value = "list";
      },
      onFinish: () => {
        saving.value = false;
      },
    }
  );
}

async function revokeGrant(g) {
  const msg = `确认撤销用户 #${g.userId} 在服务「${g.serviceId}」的角色「${g.role}」？`;
  const ok =
    typeof pfConfirm === "function"
      ? await pfConfirm(msg, { danger: true })
      : window.confirm(msg);
  if (!ok) return;

  router.delete(
    `/api/grants/${encodeURIComponent(g.serviceId)}/${encodeURIComponent(g.role)}/${encodeURIComponent(g.userId)}`,
    { preserveScroll: true }
  );
}
</script>

<template>
  <div>
    <pf-topbar title="权限分配">
      <span v-if="auth?.username" class="pf-muted text-[13px] mr-2">
        {{ auth.username }}
        <pf-badge v-if="isAdmin" tone="info">admin</pf-badge>
      </span>
      <pf-theme-toggle></pf-theme-toggle>
      <pf-button variant="default" size="sm" @click="refresh">刷新</pf-button>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="flashError" tone="danger">{{ flashError }}</pf-alert>
      <pf-alert v-if="flashSuccess" tone="ok">{{ flashSuccess }}</pf-alert>

      <div v-if="!isAuthenticated" class="pf-card">
        <p class="m-0 mb-2 font-semibold">未检测到平台登录态</p>
        <p class="pf-muted m-0">请先在平台控制台（/platform/console/）登录后访问权限分配管理台。</p>
      </div>

      <template v-else>
        <pf-alert v-if="!isAdmin" tone="info">
          当前账号（{{ auth.username }}）非平台管理员，以下仅展示您本人的业务角色分配。
        </pf-alert>

        <!-- 多列 KPI 概览 -->
        <div class="pf-kpi-grid">
          <div class="pf-kpi">
            <div class="pf-kpi-label">角色授权总数</div>
            <div class="pf-kpi-value">{{ grants.length }}</div>
          </div>
          <div class="pf-kpi">
            <div class="pf-kpi-label">覆盖服务数</div>
            <div class="pf-kpi-value">{{ serviceCount }}</div>
          </div>
          <div class="pf-kpi">
            <div class="pf-kpi-label">不同业务角色</div>
            <div class="pf-kpi-value">{{ roleCount }}</div>
          </div>
          <div class="pf-kpi">
            <div class="pf-kpi-label">操作权限</div>
            <div class="mt-1">
              <pf-badge :tone="isAdmin ? 'info' : 'default'">{{ isAdmin ? "可授予与撤销" : "仅查看本人" }}</pf-badge>
            </div>
          </div>
        </div>

        <!-- 主 Tab 切换 -->
        <div class="pf-tabs" role="tablist">
          <button type="button" class="pf-tab" :class="{ 'is-active': tab === 'list' }" @click="tab = 'list'">
            角色授权列表 ({{ grants.length }})
          </button>
          <button v-if="isAdmin" type="button" class="pf-tab" :class="{ 'is-active': tab === 'grant' }" @click="tab = 'grant'">
            新增角色授权
          </button>
        </div>

        <!-- Tab 1: 角色授权列表（限高滚动） -->
        <div v-if="tab === 'list'" class="pf-card flex flex-col gap-3">
          <div v-if="isAdmin" class="pf-toolbar flex-wrap gap-2">
            <input v-model="filterService" class="w-48" placeholder="按服务过滤（如 svc-file）" @keyup.enter="applyFilter" />
            <input v-model="filterRole" class="w-40" placeholder="按角色过滤" @keyup.enter="applyFilter" />
            <pf-button variant="default" size="sm" @click="applyFilter">筛选</pf-button>
            <pf-button v-if="filterService || filterRole" variant="ghost" size="sm" @click="resetFilter">重置</pf-button>
            <span class="pf-muted ml-auto text-[13px]">共 {{ grants.length }} 条记录</span>
          </div>

          <div class="pf-table-scroll">
            <table class="pf-table">
              <thead>
                <tr>
                  <th>服务 ID</th>
                  <th>业务角色</th>
                  <th v-if="isAdmin">用户 ID</th>
                  <th v-if="isAdmin">授权人</th>
                  <th>授权时间</th>
                  <th v-if="isAdmin">操作</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="g in grants" :key="`${g.serviceId}-${g.role}-${g.userId}`">
                  <td><span class="pf-code">{{ g.serviceId }}</span></td>
                  <td><pf-badge>{{ g.role }}</pf-badge></td>
                  <td v-if="isAdmin">{{ g.userId }}</td>
                  <td v-if="isAdmin" class="pf-muted">{{ g.grantedBy || "—" }}</td>
                  <td class="pf-muted whitespace-nowrap">{{ formatTime(g.createdAt) }}</td>
                  <td v-if="isAdmin" class="whitespace-nowrap">
                    <pf-button variant="danger" size="sm" @click="revokeGrant(g)">撤销</pf-button>
                  </td>
                </tr>
                <tr v-if="!grants.length">
                  <td :colspan="isAdmin ? 6 : 3">
                    <span class="pf-muted">（暂无角色分配记录）</span>
                  </td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>

        <!-- Tab 2: 新增角色授权 -->
        <div v-if="tab === 'grant' && isAdmin" class="pf-card">
          <h3 class="m-0 mb-3 text-[15px] font-semibold">授予业务角色</h3>
          <form class="pf-form" @submit.prevent="submitGrant">
            <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
              <div class="pf-field">
                <label for="grant-service">目标服务 ID</label>
                <input id="grant-service" v-model="form.service" placeholder="如 svc-file" />
                <span v-if="errors?.service" class="text-[12px] text-rose-600">{{ errors.service }}</span>
              </div>
              <div class="pf-field">
                <label for="grant-role">业务角色名</label>
                <input id="grant-role" v-model="form.role" placeholder="如 editor / auditor" />
                <span v-if="errors?.role" class="text-[12px] text-rose-600">{{ errors.role }}</span>
              </div>
              <div class="pf-field">
                <label for="grant-uid">用户 ID</label>
                <input id="grant-uid" v-model="form.userId" type="number" min="1" placeholder="如 2" />
                <span v-if="errors?.userId" class="text-[12px] text-rose-600">{{ errors.userId }}</span>
              </div>
            </div>
            <div class="pf-toolbar mt-3">
              <pf-button variant="primary" :loading="saving || undefined" @click="submitGrant">确认授予</pf-button>
              <pf-button variant="ghost" @click="tab = 'list'">返回列表</pf-button>
            </div>
          </form>
        </div>
      </template>
    </div>
  </div>
</template>
