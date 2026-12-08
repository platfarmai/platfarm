<script setup>
import { ref, computed, watch } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({ authenticated: false, isAdmin: false }) },
  backend: { type: String, default: "postgres" },
  items: { type: Array, default: () => [] },
  filters: { type: Object, default: () => ({ namespace: "" }) },
  flash: { type: Object, default: () => ({}) },
  errors: { type: Object, default: () => ({}) },
});

const consoleBase = "/api/config/console";
const tab = ref("items");
const saving = ref(false);
const localErr = ref("");

const filterNamespace = ref(props.filters?.namespace || "");
watch(
  () => props.filters,
  (next) => {
    filterNamespace.value = next?.namespace || "";
  }
);

const form = ref({
  namespace: "default",
  key: "",
  valType: "text",
  value: "",
  encrypted: false,
});

const isAdmin = computed(() => !!props.auth?.isAdmin);
const isAuthenticated = computed(() => !!props.auth?.authenticated);
const secretCount = computed(() => props.items.filter((it) => it.encrypted).length);
const namespaceCount = computed(() => new Set(props.items.map((it) => it.namespace)).size);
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
  router.reload({ only: ["items", "auth", "backend"] });
}

function applyFilter() {
  const query = {};
  if (filterNamespace.value.trim()) query.namespace = filterNamespace.value.trim();
  router.get(consoleBase, query, {
    preserveState: true,
    preserveScroll: true,
    only: ["items", "filters"],
  });
}

function resetFilter() {
  filterNamespace.value = "";
  router.get(consoleBase, {}, {
    preserveState: true,
    preserveScroll: true,
    only: ["items", "filters"],
  });
}

function editItem(it) {
  form.value = {
    namespace: it.namespace,
    key: it.key,
    valType: it.valType || "text",
    value: it.encrypted ? "" : it.value,
    encrypted: !!it.encrypted,
  };
  tab.value = "edit";
}

function submitSave() {
  localErr.value = "";
  const ns = form.value.namespace.trim() || "default";
  const key = form.value.key.trim();
  if (!key) {
    localErr.value = "请填写配置键名";
    return;
  }
  saving.value = true;
  router.post(
    `${consoleBase}/save`,
    {
      namespace: ns,
      key,
      valType: form.value.valType,
      value: form.value.value,
      encrypted: form.value.encrypted || form.value.valType === "secret",
    },
    {
      preserveScroll: true,
      onSuccess: () => {
        form.value = { namespace: ns, key: "", valType: "text", value: "", encrypted: false };
        tab.value = "items";
      },
      onFinish: () => {
        saving.value = false;
      },
    }
  );
}

async function removeItem(it) {
  const msg = `确认删除命名空间「${it.namespace}」下的配置项「${it.key}」？`;
  const ok =
    typeof pfConfirm === "function" ? await pfConfirm(msg, { danger: true }) : window.confirm(msg);
  if (!ok) return;
  router.delete(
    `/api/config/items/${encodeURIComponent(it.namespace)}/${encodeURIComponent(it.key)}`,
    { preserveScroll: true }
  );
}
</script>

<template>
  <div>
    <pf-topbar title="动态配置与密钥中心">
      <pf-badge tone="info" class="mr-2">上游驱动: {{ backend }}</pf-badge>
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
        <p class="pf-muted m-0">请先在平台控制台（/platform/console/）登录后访问动态配置中心。</p>
      </div>

      <template v-else>
        <!-- 多列 KPI 概览 -->
        <div class="pf-kpi-grid">
          <div class="pf-kpi">
            <div class="pf-kpi-label">配置总条目</div>
            <div class="pf-kpi-value">{{ items.length }}</div>
          </div>
          <div class="pf-kpi">
            <div class="pf-kpi-label">AES-GCM 加密密钥</div>
            <div class="pf-kpi-value text-amber-600">{{ secretCount }}</div>
          </div>
          <div class="pf-kpi">
            <div class="pf-kpi-label">命名空间数量</div>
            <div class="pf-kpi-value">{{ namespaceCount }}</div>
          </div>
          <div class="pf-kpi">
            <div class="pf-kpi-label">底层存储驱动</div>
            <div class="mt-1"><pf-badge tone="info">{{ backend }}</pf-badge></div>
          </div>
        </div>

        <!-- 主 Tab 切换 -->
        <div class="pf-tabs" role="tablist">
          <button type="button" class="pf-tab" :class="{ 'is-active': tab === 'items' }" @click="tab = 'items'">
            配置与密钥列表 ({{ items.length }})
          </button>
          <button v-if="isAdmin" type="button" class="pf-tab" :class="{ 'is-active': tab === 'edit' }" @click="tab = 'edit'">
            新增 / 更新配置
          </button>
          <button type="button" class="pf-tab" :class="{ 'is-active': tab === 'compat' }" @click="tab = 'compat'">
            Nacos / Apollo 互通
          </button>
        </div>

        <!-- Tab 1: 配置与密钥列表（限高滚动） -->
        <div v-if="tab === 'items'" class="pf-card flex flex-col gap-3">
          <div class="pf-toolbar flex-wrap gap-2">
            <input
              v-model="filterNamespace"
              class="w-56"
              placeholder="按命名空间过滤（如 default）"
              @keyup.enter="applyFilter"
            />
            <pf-button variant="default" size="sm" @click="applyFilter">筛选</pf-button>
            <pf-button v-if="filterNamespace" variant="ghost" size="sm" @click="resetFilter">重置</pf-button>
            <span class="pf-muted ml-auto text-[13px]">共 {{ items.length }} 项配置</span>
          </div>

          <div class="pf-table-scroll">
            <table class="pf-table">
              <thead>
                <tr>
                  <th>命名空间</th>
                  <th>键名</th>
                  <th>类型</th>
                  <th>值预览</th>
                  <th>版本</th>
                  <th>更新人</th>
                  <th>更新时间</th>
                  <th v-if="isAdmin">操作</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="it in items" :key="`${it.namespace}/${it.key}`">
                  <td><pf-badge>{{ it.namespace }}</pf-badge></td>
                  <td><span class="pf-code">{{ it.key }}</span></td>
                  <td>
                    <pf-badge :tone="it.encrypted ? 'warn' : 'default'">
                      {{ it.encrypted ? "secret (AES-GCM)" : it.valType }}
                    </pf-badge>
                  </td>
                  <td><span class="pf-code">{{ it.value }}</span></td>
                  <td>v{{ it.version }}</td>
                  <td class="pf-muted">{{ it.updatedBy || "—" }}</td>
                  <td class="pf-muted whitespace-nowrap">{{ formatTime(it.updatedAt) }}</td>
                  <td v-if="isAdmin" class="whitespace-nowrap">
                    <div class="flex gap-1.5">
                      <pf-button variant="default" size="sm" @click="editItem(it)">编辑</pf-button>
                      <pf-button variant="danger" size="sm" @click="removeItem(it)">删除</pf-button>
                    </div>
                  </td>
                </tr>
                <tr v-if="!items.length">
                  <td :colspan="isAdmin ? 8 : 7"><span class="pf-muted">（暂无配置项）</span></td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>

        <!-- Tab 2: 新增 / 更新配置 -->
        <div v-if="tab === 'edit' && isAdmin" class="pf-card">
          <h3 class="m-0 mb-3 text-[15px] font-semibold">发布动态配置 / 加密密钥</h3>
          <form class="pf-form" @submit.prevent="submitSave">
            <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
              <div class="pf-field">
                <label>命名空间 (Namespace / Group)</label>
                <input v-model="form.namespace" placeholder="default / svc-cms" />
                <span v-if="errors?.namespace" class="text-[12px] text-rose-600">{{ errors.namespace }}</span>
              </div>
              <div class="pf-field">
                <label>配置键名 (Key / DataId)</label>
                <input v-model="form.key" placeholder="如 llm.api_key / feature.flag" />
                <span v-if="errors?.key" class="text-[12px] text-rose-600">{{ errors.key }}</span>
              </div>
              <div class="pf-field">
                <label>类型</label>
                <select v-model="form.valType">
                  <option value="text">普通文本 (text)</option>
                  <option value="json">JSON 配置 (json)</option>
                  <option value="yaml">YAML 配置 (yaml)</option>
                  <option value="secret">AES-GCM 加密密钥 (secret)</option>
                </select>
              </div>
            </div>
            <div class="pf-field mt-3">
              <label>配置值</label>
              <textarea v-model="form.value" rows="4" placeholder="输入配置内容或密钥明文（secret 类型将自动 AES-256-GCM 密文落库）"></textarea>
            </div>
            <div class="pf-toolbar mt-3">
              <pf-button variant="primary" :loading="saving || undefined" @click="submitSave">发布生效</pf-button>
              <pf-button variant="ghost" @click="tab = 'items'">返回列表</pf-button>
            </div>
          </form>
        </div>

        <!-- Tab 3: 双向互通说明 -->
        <div v-if="tab === 'compat'" class="pf-card flex flex-col gap-3">
          <h3 class="m-0 text-[15px] font-semibold">Nacos / Apollo 客户端双向互通端点</h3>
          <p class="pf-muted text-[13px] m-0">
            现有微服务可零改造接入 PlatFarm 配置中心，所有 secret 项均以 AES-256-GCM 密文落库：
          </p>
          <div class="grid grid-cols-1 md:grid-cols-2 gap-3">
            <div class="pf-kpi">
              <div class="pf-kpi-label">Nacos 兼容接口</div>
              <div class="mt-1"><span class="pf-code">/api/config/compat/nacos/v1/cs/configs</span></div>
            </div>
            <div class="pf-kpi">
              <div class="pf-kpi-label">Apollo 兼容接口</div>
              <div class="mt-1"><span class="pf-code">/api/config/compat/apollo/configs/:appId/:cluster/:ns</span></div>
            </div>
          </div>
        </div>
      </template>
    </div>
  </div>
</template>
