<script setup>
import { ref, computed, watch } from "vue";
import { router } from "@inertiajs/vue3";
import Providers from "../../views/Providers.vue";
import Aliases from "../../views/Aliases.vue";
import Keys from "../../views/Keys.vue";
import CliWorkbench from "../../views/CliWorkbench.vue";
import ProxyNet from "../../views/ProxyNet.vue";
import Usage from "../../views/Usage.vue";

const props = defineProps({
  auth: { type: Object, default: () => ({ authenticated: false, isAdmin: false }) },
  tab: { type: String, default: "providers" },
  days: { type: Number, default: 7 },
  providers: { type: Array, default: () => [] },
  aliases: { type: Array, default: () => [] },
  keys: { type: Array, default: () => [] },
  usage: { type: Object, default: () => ({ byKey: [], byModel: [], recent: [] }) },
  cliOverview: { type: Object, default: () => ({ workerOnline: false, runners: [], tasks: [] }) },
  proxyOverview: { type: Object, default: () => ({ configured: false, reachable: false }) },
  flash: { type: Object, default: () => ({}) },
  errors: { type: Object, default: () => ({}) },
});

const TABS = [
  { id: "providers", label: "API 上游 Provider", only: ["providers", "tab"] },
  { id: "aliases", label: "模型别名", only: ["aliases", "providers", "tab"] },
  { id: "keys", label: "虚拟 Key", only: ["keys", "tab"] },
  { id: "cli", label: "CLI 工作台 & Web 终端", only: ["cliOverview", "tab"] },
  { id: "proxy", label: "代理网络", only: ["proxyOverview", "tab"] },
  { id: "usage", label: "用量统计", only: ["usage", "days", "tab"] },
];

const view = ref(props.tab || "providers");
watch(
  () => props.tab,
  (next) => {
    if (next) view.value = next;
  }
);

const isAuthenticated = computed(() => !!props.auth?.authenticated);
const isAdmin = computed(() => !!props.auth?.isAdmin);
const flashSuccess = computed(() => props.flash?.success || "");
const flashError = computed(() => props.flash?.error || "");

function onTab(t) {
  view.value = t.id;
  router.get(
    "/api/ai/console",
    { tab: t.id, ...(t.id === "usage" ? { days: props.days } : {}) },
    {
      preserveState: true,
      preserveScroll: true,
      only: t.only,
    }
  );
}

function refreshActiveTab() {
  const current = TABS.find((t) => t.id === view.value) || TABS[0];
  router.reload({ only: current.only });
}
</script>

<template>
  <div>
    <pf-topbar title="AI 中心">
      <span v-if="auth?.username" class="pf-muted text-[13px] mr-2">
        {{ auth.username }}
        <pf-badge v-if="isAdmin" tone="info">admin</pf-badge>
      </span>
      <pf-theme-toggle></pf-theme-toggle>
      <pf-button variant="default" size="sm" @click="refreshActiveTab">刷新</pf-button>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="flashError" tone="danger" class="mb-4">{{ flashError }}</pf-alert>
      <pf-alert v-if="flashSuccess" tone="ok" class="mb-4">{{ flashSuccess }}</pf-alert>

      <div v-if="!isAuthenticated" class="ai-denied">
        <p class="ai-denied-title">未登录平台控制台</p>
        <p class="pf-muted m-0">请先在 <a href="/platform/console/">/platform/console/</a> 登录后管理 AI 网关。</p>
      </div>

      <div v-else-if="!isAdmin" class="ai-denied">
        <p class="ai-denied-title">需要 admin 角色</p>
        <p class="pf-muted m-0">
          当前账号 {{ auth?.username || "—" }}（{{ auth?.role || "未知" }}）无权管理 AI 网关。
        </p>
      </div>

      <template v-else>
        <nav class="ai-nav" role="tablist">
          <button
            v-for="t in TABS"
            :key="t.id"
            type="button"
            class="ai-nav-btn"
            :class="{ active: view === t.id }"
            role="tab"
            :aria-selected="view === t.id"
            @click="onTab(t)"
          >
            {{ t.label }}
          </button>
        </nav>

        <div class="mt-4">
          <Providers v-if="view === 'providers'" :providers="providers" />
          <Aliases v-else-if="view === 'aliases'" :aliases="aliases" :providers="providers" />
          <Keys v-else-if="view === 'keys'" :keys="keys" :created-key="flash?.createdKey || null" />
          <CliWorkbench v-else-if="view === 'cli'" :overview="cliOverview" />
          <ProxyNet v-else-if="view === 'proxy'" :proxy-overview="proxyOverview" />
          <Usage v-else-if="view === 'usage'" :usage="usage" :days="days" />
        </div>
      </template>
    </div>
  </div>
</template>

<style>
.ai-nav {
  display: flex;
  gap: 4px;
  border-bottom: 1px solid var(--pf-border);
  padding-bottom: 0;
  overflow-x: auto;
}
.ai-nav-btn {
  appearance: none;
  background: transparent;
  border: 0;
  border-bottom: 2px solid transparent;
  margin-bottom: -1px;
  padding: 10px 14px;
  font: inherit;
  font-size: var(--pf-fs-14);
  color: var(--pf-text-muted);
  cursor: pointer;
  white-space: nowrap;
}
.ai-nav-btn:hover {
  color: var(--pf-text);
}
.ai-nav-btn.active {
  color: var(--pf-accent);
  border-bottom-color: var(--pf-accent);
  font-weight: 600;
}
.ai-denied {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  min-height: 280px;
  text-align: center;
  gap: 8px;
}
.ai-denied-title {
  margin: 0;
  font-size: var(--pf-fs-20);
  font-weight: 600;
}
.ai-mono {
  font-family: var(--pf-font-mono);
  font-size: var(--pf-fs-13);
}
.ai-form-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(200px, 1fr));
  gap: 12px;
}
.ai-key-box {
  border: 1px solid var(--pf-warning);
  background: var(--pf-accent-weak);
  border-radius: var(--pf-radius-lg);
  padding: 14px 16px;
}
.ai-key-value {
  font-family: var(--pf-font-mono);
  font-size: var(--pf-fs-14);
  word-break: break-all;
  margin: 8px 0 12px;
  padding: 10px 12px;
  background: var(--pf-surface);
  border: 1px solid var(--pf-border);
  border-radius: var(--pf-radius);
}
.ai-hint {
  font-size: var(--pf-fs-13);
  color: var(--pf-text-muted);
  margin: 4px 0 0;
}
.ai-err {
  color: var(--pf-danger);
  font-weight: 600;
}
</style>
