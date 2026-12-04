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
const showTopup = ref(false);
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
        showTopup.value = false;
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
      <pf-button v-if="isAdmin" variant="primary" size="sm" @click="showTopup = !showTopup">
        {{ showTopup ? "收起表单" : "额度充值" }}
      </pf-button>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="flashError" tone="danger" class="mb-4">{{ flashError }}</pf-alert>
      <pf-alert v-if="flashSuccess" tone="ok" class="mb-4">{{ flashSuccess }}</pf-alert>

      <div v-if="!isAuthenticated" class="pf-card mt-4">
        <p class="m-0 mb-2 font-semibold">未检测到平台登录态</p>
        <p class="pf-muted m-0">请先在平台控制台（/platform/console/）登录后访问计量账本。</p>
      </div>

      <template v-else>
        <div class="pf-card mb-4 flex items-center justify-between flex-wrap gap-4">
          <div>
            <div class="pf-muted text-[13px]">租户 #{{ tenantId }} 当前可用额度 (Credits)</div>
            <div class="text-[28px] font-bold mt-1">{{ balance }}</div>
          </div>
          <div v-if="isAdmin && auth?.tenantId === 0" class="pf-toolbar gap-2">
            <div class="pf-field w-36">
              <input v-model="targetTenant" type="number" min="0" placeholder="切换租户 ID" @keyup.enter="switchTenant" />
            </div>
            <pf-button variant="default" size="sm" @click="switchTenant">查看租户</pf-button>
          </div>
        </div>

        <div v-if="isAdmin && showTopup" class="pf-card mb-4">
          <h3 class="m-0 mb-3 text-[16px] font-semibold">为租户 #{{ targetTenant }} 授信充值</h3>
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
              <pf-button variant="ghost" @click="showTopup = false">取消</pf-button>
            </div>
          </form>
        </div>

        <div class="pf-card flex flex-col gap-3">
          <div class="flex items-center justify-between">
            <h3 class="m-0 text-[15px] font-semibold">幂等账单流水</h3>
            <span class="pf-muted text-[13px]">最近 {{ entries.length }} 笔</span>
          </div>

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
      </template>
    </div>
  </div>
</template>
