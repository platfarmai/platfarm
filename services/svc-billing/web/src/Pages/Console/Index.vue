<script setup>
import { ref, computed, watch } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({ authenticated: false, isAdmin: false }) },
  tenantId: { type: Number, default: 0 },
  wallet: { type: Object, default: () => ({ balance: 0, entries: [] }) },
  flash: { type: Object, default: () => ({}) },
  errors: { type: Object, default: () => ({}) },
});

const consoleBase = "/api/billing/console";
const tab = ref("ledger");
const saving = ref(false);
const localErr = ref("");
const targetTenant = ref(props.tenantId || 0);

watch(
  () => props.tenantId,
  (next) => {
    targetTenant.value = next || 0;
  }
);

const form = ref({
  amount: 1000,
  subject: "平台管理员手工授信额度",
});

const isAdmin = computed(() => !!props.auth?.isAdmin);
const isAuthenticated = computed(() => !!props.auth?.authenticated);
const entries = computed(() => props.wallet?.entries || []);
const balance = computed(() => props.wallet?.balance ?? 0);
const totalCharged = computed(() =>
  entries.value.filter((e) => e.kind === "charge").reduce((acc, e) => acc + (Number(e.amount) || 0), 0)
);
const totalTopup = computed(() =>
  entries.value.filter((e) => e.kind !== "charge").reduce((acc, e) => acc + (Number(e.amount) || 0), 0)
);
const flashSuccess = computed(() => props.flash?.success || "");
const flashError = computed(() => localErr.value || props.flash?.error || "");

function formatTime(iso) {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return String(iso);
  const pad = (n) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

function refresh() {
  router.reload({ only: ["wallet", "auth", "tenantId"] });
}

function switchTenant() {
  router.get(consoleBase, { tenantId: Number(targetTenant.value) || 0 }, {
    preserveState: true,
    preserveScroll: true,
    only: ["wallet", "tenantId"],
  });
}

function submitTopup() {
  localErr.value = "";
  const amt = Number(form.value.amount);
  if (!Number.isInteger(amt) || amt <= 0) {
    localErr.value = "充值额度须为正整数";
    return;
  }
  saving.value = true;
  router.post(
    `${consoleBase}/topup`,
    {
      tenantId: Number(targetTenant.value) || 0,
      amount: amt,
      subject: form.value.subject,
    },
    {
      preserveScroll: true,
      onSuccess: () => {
        tab.value = "ledger";
      },
      onFinish: () => {
        saving.value = false;
      },
    }
  );
}
</script>

<template>
  <div>
    <pf-topbar title="多租户计量与额度账本">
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
        <p class="pf-muted m-0">请先在平台控制台（/platform/console/）登录后访问计量账本。</p>
      </div>

      <template v-else>
        <!-- 多列 KPI 概览卡 -->
        <div class="pf-kpi-grid">
          <div class="pf-kpi">
            <div class="pf-kpi-label">租户 #{{ tenantId }} 可用额度 (Credits)</div>
            <div class="pf-kpi-value text-emerald-600">{{ balance }}</div>
          </div>
          <div class="pf-kpi">
            <div class="pf-kpi-label">最近流水笔数</div>
            <div class="pf-kpi-value">{{ entries.length }}</div>
          </div>
          <div class="pf-kpi">
            <div class="pf-kpi-label">近期累计入账 (+)</div>
            <div class="pf-kpi-value text-blue-600">+{{ totalTopup }}</div>
          </div>
          <div class="pf-kpi">
            <div class="pf-kpi-label">近期累计扣费 (-)</div>
            <div class="pf-kpi-value text-amber-600">-{{ totalCharged }}</div>
          </div>
        </div>

        <!-- 主 Tab 切换 + 超管租户切换 -->
        <div class="flex items-center justify-between flex-wrap gap-3">
          <div class="pf-tabs" role="tablist">
            <button type="button" class="pf-tab" :class="{ 'is-active': tab === 'ledger' }" @click="tab = 'ledger'">
              幂等账单流水 ({{ entries.length }})
            </button>
            <button v-if="isAdmin" type="button" class="pf-tab" :class="{ 'is-active': tab === 'topup' }" @click="tab = 'topup'">
              管理员授信充值
            </button>
          </div>

          <div v-if="isAdmin && auth?.tenantId === 0" class="pf-toolbar gap-2">
            <input
              v-model="targetTenant"
              type="number"
              min="0"
              class="w-36"
              placeholder="切换租户 ID"
              @keyup.enter="switchTenant"
            />
            <pf-button variant="default" size="sm" @click="switchTenant">切换租户</pf-button>
          </div>
        </div>

        <!-- Tab 1: 幂等账单流水（限高滚动） -->
        <div v-if="tab === 'ledger'" class="pf-card flex flex-col gap-3">
          <div class="flex items-center justify-between">
            <h3 class="m-0 text-[15px] font-semibold">租户 #{{ tenantId }} 幂等账单流水</h3>
            <span class="pf-muted text-[13px]">最近 {{ entries.length }} 笔</span>
          </div>

          <div class="pf-table-scroll">
            <table class="pf-table">
              <thead>
                <tr>
                  <th>流水号</th>
                  <th>时间</th>
                  <th>类型</th>
                  <th>变动额度</th>
                  <th>变动后余额</th>
                  <th>调用服务</th>
                  <th>摘要 / 幂等键</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="e in entries" :key="e.id">
                  <td class="pf-muted">#{{ e.id }}</td>
                  <td class="pf-muted whitespace-nowrap">{{ formatTime(e.createdAt) }}</td>
                  <td>
                    <pf-badge :tone="e.kind === 'charge' ? 'warn' : 'ok'">{{ e.kind }}</pf-badge>
                  </td>
                  <td class="font-semibold">{{ e.kind === "charge" ? `-${e.amount}` : `+${e.amount}` }}</td>
                  <td>{{ e.balanceAfter }}</td>
                  <td><span class="pf-code">{{ e.service }}</span></td>
                  <td class="text-[12px]">
                    <div>{{ e.subject || "—" }}</div>
                    <div class="pf-muted">{{ e.idempotencyKey }}</div>
                  </td>
                </tr>
                <tr v-if="!entries.length">
                  <td colspan="7"><span class="pf-muted">（暂无额度变动流水）</span></td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>

        <!-- Tab 2: 管理员授信充值 -->
        <div v-if="tab === 'topup' && isAdmin" class="pf-card">
          <h3 class="m-0 mb-3 text-[15px] font-semibold">为租户 #{{ targetTenant }} 授信充值</h3>
          <form class="pf-form" @submit.prevent="submitTopup">
            <div class="grid grid-cols-1 md:grid-cols-2 gap-3">
              <div class="pf-field">
                <label>充值额度 (Credits)</label>
                <input v-model="form.amount" type="number" min="1" />
              </div>
              <div class="pf-field">
                <label>账单摘要</label>
                <input v-model="form.subject" placeholder="如：月度套餐授信" />
              </div>
            </div>
            <div class="pf-toolbar mt-3">
              <pf-button variant="primary" :loading="saving || undefined" @click="submitTopup">确认充值</pf-button>
              <pf-button variant="ghost" @click="tab = 'ledger'">返回流水</pf-button>
            </div>
          </form>
        </div>
      </template>
    </div>
  </div>
</template>
