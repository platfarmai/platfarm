<script setup>
import { ref, computed } from "vue";
import { router } from "@inertiajs/vue3";
import { formatAbs, confirmDanger } from "../utils.js";

const props = defineProps({
  providers: { type: Array, default: () => [] },
});

const adminBase = "/api/ai/admin";
const showAdd = ref(false);
const editing = ref(null);
const saving = ref(false);
const form = ref({
  name: "",
  kind: "anthropic",
  baseUrl: "",
  proxyMode: "auto",
  proxyUrl: "",
  apiKey: "",
});
const editForm = ref({
  baseUrl: "",
  proxyMode: "auto",
  proxyUrl: "",
  apiKey: "",
  enabled: true,
});

const empty = computed(() => !props.providers?.length);

function proxyLabel(p) {
  const m = p.proxyMode || "auto";
  if (m === "direct") return "直连 (direct)";
  if (m === "proxy") return "平台代理 (proxy)";
  if (m === "custom") return `专属代理 (${p.proxyUrl || "—"})`;
  return "智能分流 (auto)";
}

function refresh() {
  router.reload({ only: ["providers"] });
}

function create() {
  if (!form.value.name.trim() || !form.value.apiKey.trim()) return;
  saving.value = true;
  const body = {
    name: form.value.name.trim(),
    kind: form.value.kind,
    proxyMode: form.value.proxyMode,
    proxyUrl: form.value.proxyMode === "custom" ? form.value.proxyUrl.trim() : "",
    apiKey: form.value.apiKey,
  };
  if (form.value.baseUrl.trim()) body.baseUrl = form.value.baseUrl.trim();
  router.post(`${adminBase}/providers`, body, {
    preserveScroll: true,
    onSuccess: () => {
      showAdd.value = false;
      form.value = { name: "", kind: "anthropic", baseUrl: "", proxyMode: "auto", proxyUrl: "", apiKey: "" };
    },
    onFinish: () => {
      saving.value = false;
    },
  });
}

function openEdit(p) {
  editing.value = p;
  editForm.value = {
    baseUrl: p.baseUrl || "",
    proxyMode: p.proxyMode || "auto",
    proxyUrl: p.proxyUrl || "",
    apiKey: "",
    enabled: !!p.enabled,
  };
}

function saveEdit() {
  if (!editing.value) return;
  saving.value = true;
  const body = {
    baseUrl: editForm.value.baseUrl.trim(),
    proxyMode: editForm.value.proxyMode,
    proxyUrl: editForm.value.proxyMode === "custom" ? editForm.value.proxyUrl.trim() : "",
    enabled: !!editForm.value.enabled,
  };
  if (editForm.value.apiKey.trim()) body.apiKey = editForm.value.apiKey;
  router.patch(`${adminBase}/providers/${editing.value.id}`, body, {
    preserveScroll: true,
    onSuccess: () => {
      editing.value = null;
    },
    onFinish: () => {
      saving.value = false;
    },
  });
}

function toggleEnabled(p) {
  router.patch(`${adminBase}/providers/${p.id}`, { enabled: !p.enabled }, { preserveScroll: true });
}

async function remove(p) {
  if (!(await confirmDanger(`删除 Provider「${p.name}」？关联别名可能失效。`))) return;
  router.delete(`${adminBase}/providers/${p.id}`, {
    preserveScroll: true,
    onSuccess: () => {
      if (editing.value?.id === p.id) editing.value = null;
    },
  });
}
</script>

<template>
  <div>
    <div class="pf-toolbar mb-4">
      <pf-button variant="default" size="sm" @click="refresh">刷新</pf-button>
      <pf-button variant="primary" size="sm" @click="showAdd = !showAdd">
        {{ showAdd ? "收起表单" : "添加 Provider" }}
      </pf-button>
    </div>

    <div v-if="showAdd" class="pf-card mb-4">
      <h3 class="m-0 mb-3 text-[16px] font-semibold">添加上游 Provider</h3>
      <form class="pf-form" @submit.prevent="create">
        <div class="ai-form-grid">
          <div class="pf-field">
            <label for="prov-name">名称</label>
            <input id="prov-name" v-model="form.name" placeholder="如 anthropic-default / deepseek" />
          </div>
          <div class="pf-field">
            <label for="prov-kind">协议</label>
            <select id="prov-kind" v-model="form.kind">
              <option value="anthropic">Anthropic Messages</option>
              <option value="openai">OpenAI Chat Completions</option>
            </select>
          </div>
          <div class="pf-field">
            <label for="prov-base">Base URL</label>
            <input
              id="prov-base"
              v-model="form.baseUrl"
              :placeholder="form.kind === 'openai' ? 'https://api.openai.com/v1' : 'https://api.anthropic.com'"
            />
            <p class="ai-hint">
              {{
                form.kind === "openai"
                  ? "OpenAI 兼容网关（DeepSeek / 百炼 / one-api 等），URL 需含 /v1"
                  : "Anthropic Messages 协议网关，URL 不含 /v1"
              }}
            </p>
          </div>
          <div class="pf-field">
            <label for="prov-proxy">出网代理策略</label>
            <select id="prov-proxy" v-model="form.proxyMode">
              <option value="auto">智能分流 (国内/内网直连，海外走代理)</option>
              <option value="direct">强制直连 (不经过代理)</option>
              <option value="proxy">强制走平台代理 (PF_OUTBOUND_PROXY)</option>
              <option value="custom">指定专属代理 URL</option>
            </select>
          </div>
          <div v-if="form.proxyMode === 'custom'" class="pf-field">
            <label>专属代理地址</label>
            <input v-model="form.proxyUrl" placeholder="http://10.0.0.254:7897" />
          </div>
          <div class="pf-field">
            <label for="prov-key">API Key</label>
            <input id="prov-key" v-model="form.apiKey" type="password" placeholder="上游密钥" autocomplete="off" />
          </div>
        </div>
        <div class="pf-toolbar mt-3">
          <pf-button variant="primary" :loading="saving || undefined" @click="create">创建</pf-button>
          <pf-button variant="ghost" @click="showAdd = false">取消</pf-button>
        </div>
      </form>
    </div>

    <div v-if="editing" class="pf-card mb-4">
      <h3 class="m-0 mb-3 text-[16px] font-semibold">编辑 {{ editing.name }}</h3>
      <form class="pf-form" @submit.prevent="saveEdit">
        <div class="ai-form-grid">
          <div class="pf-field">
            <label for="edit-base">Base URL</label>
            <input id="edit-base" v-model="editForm.baseUrl" placeholder="https://api.anthropic.com" />
          </div>
          <div class="pf-field">
            <label>出网代理策略</label>
            <select v-model="editForm.proxyMode">
              <option value="auto">智能分流 (auto)</option>
              <option value="direct">强制直连 (direct)</option>
              <option value="proxy">强制走平台代理 (proxy)</option>
              <option value="custom">指定专属代理 (custom)</option>
            </select>
          </div>
          <div v-if="editForm.proxyMode === 'custom'" class="pf-field">
            <label>专属代理地址</label>
            <input v-model="editForm.proxyUrl" placeholder="http://10.0.0.254:7897" />
          </div>
          <div class="pf-field">
            <label for="edit-key">API Key</label>
            <input
              id="edit-key"
              v-model="editForm.apiKey"
              type="password"
              placeholder="留空不改"
              autocomplete="off"
            />
            <p class="ai-hint">留空保留原密钥</p>
          </div>
          <div class="pf-field">
            <label for="edit-enabled">启用</label>
            <select id="edit-enabled" v-model="editForm.enabled">
              <option :value="true">启用</option>
              <option :value="false">停用</option>
            </select>
          </div>
        </div>
        <div class="pf-toolbar mt-3">
          <pf-button variant="primary" :loading="saving || undefined" @click="saveEdit">保存</pf-button>
          <pf-button variant="ghost" @click="editing = null">取消</pf-button>
        </div>
      </form>
    </div>

    <div v-if="empty" class="pf-card">
      <pf-empty>暂无上游 Provider，请先添加。</pf-empty>
    </div>

    <div v-else class="pf-card">
      <table class="pf-table">
        <thead>
          <tr>
            <th>名称</th>
            <th>协议</th>
            <th>Base URL</th>
            <th>出网策略</th>
            <th>Key</th>
            <th>状态</th>
            <th>创建时间</th>
            <th>操作</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="p in providers" :key="p.id">
            <td>{{ p.name }}</td>
            <td><span class="pf-badge">{{ p.kind || "anthropic" }}</span></td>
            <td class="ai-mono">{{ p.baseUrl || "—" }}</td>
            <td><pf-badge tone="info">{{ proxyLabel(p) }}</pf-badge></td>
            <td class="ai-mono">{{ p.keyMasked || "****" }}</td>
            <td>
              <span class="pf-dot" :data-tone="p.enabled ? 'ok' : 'danger'">
                {{ p.enabled ? "启用" : "停用" }}
              </span>
            </td>
            <td class="pf-muted">{{ formatAbs(p.createdAt) }}</td>
            <td class="whitespace-nowrap space-x-1.5">
              <pf-button variant="default" size="sm" @click="toggleEnabled(p)">
                {{ p.enabled ? "停用" : "启用" }}
              </pf-button>
              <pf-button variant="default" size="sm" @click="openEdit(p)">编辑</pf-button>
              <pf-button variant="danger" size="sm" @click="remove(p)">删除</pf-button>
            </td>
          </tr>
        </tbody>
      </table>
    </div>
  </div>
</template>
