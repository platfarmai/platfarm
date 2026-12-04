<script setup>
import { ref, computed, watch } from "vue";
import { router } from "@inertiajs/vue3";
import { formatAbs, confirmDanger, toastOk } from "../utils.js";

const props = defineProps({
  keys: { type: Array, default: () => [] },
  createdKey: { type: Object, default: null },
});

const adminBase = "/api/ai/admin";
const showAdd = ref(false);
const saving = ref(false);
const dismissedCreated = ref(false);
const form = ref({ name: "" });

watch(
  () => props.createdKey,
  (next) => {
    if (next) dismissedCreated.value = false;
  }
);

const created = computed(() => (dismissedCreated.value ? null : props.createdKey));
const empty = computed(() => !props.keys?.length);

function refresh() {
  router.reload({ only: ["keys"] });
}

function create() {
  const name = form.value.name.trim();
  if (!name) return;
  saving.value = true;
  dismissedCreated.value = false;
  router.post(
    `${adminBase}/keys`,
    { name },
    {
      preserveScroll: true,
      onSuccess: () => {
        form.value = { name: "" };
        showAdd.value = false;
      },
      onFinish: () => {
        saving.value = false;
      },
    }
  );
}

async function copyKey() {
  if (!created.value?.key) return;
  try {
    await navigator.clipboard.writeText(created.value.key);
    toastOk("已复制到剪贴板");
  } catch {
    // ignore clipboard failures in headless environments
  }
}

function toggleEnabled(k) {
  router.patch(`${adminBase}/keys/${k.id}`, { enabled: !k.enabled }, { preserveScroll: true });
}

async function remove(k) {
  if (!(await confirmDanger(`删除虚拟 Key「${k.name}」？调用方将立即失效。`))) return;
  router.delete(`${adminBase}/keys/${k.id}`, {
    preserveScroll: true,
    onSuccess: () => {
      if (created.value?.id === k.id) dismissedCreated.value = true;
    },
  });
}
</script>

<template>
  <div>
    <div class="pf-toolbar mb-4">
      <pf-button variant="default" size="sm" @click="refresh">刷新</pf-button>
      <pf-button variant="primary" size="sm" @click="showAdd = !showAdd">
        {{ showAdd ? "收起表单" : "创建虚拟 Key" }}
      </pf-button>
    </div>

    <div v-if="created" class="ai-key-box mb-4">
      <div class="flex items-start justify-between gap-3 flex-wrap">
        <div>
          <strong>明文仅此一次返回</strong>
          <p class="ai-hint m-0 mt-1">{{ created.notice }}（{{ created.name }}）</p>
        </div>
        <pf-button variant="ghost" size="sm" @click="dismissedCreated = true">关闭</pf-button>
      </div>
      <div class="ai-key-value">{{ created.key }}</div>
      <div class="pf-toolbar">
        <pf-button variant="primary" size="sm" @click="copyKey">复制</pf-button>
      </div>
    </div>

    <div v-if="showAdd" class="pf-card mb-4">
      <h3 class="m-0 mb-3 text-[16px] font-semibold">创建虚拟 Key</h3>
      <form class="pf-form" @submit.prevent="create">
        <div class="pf-field max-w-md">
          <label for="key-name">名称</label>
          <input id="key-name" v-model="form.name" placeholder="调用方服务名，如 svc-gitpulse" />
          <p class="ai-hint">建议使用调用方服务名，便于用量归属</p>
        </div>
        <div class="pf-toolbar mt-3">
          <pf-button variant="primary" :loading="saving || undefined" @click="create">创建</pf-button>
          <pf-button variant="ghost" @click="showAdd = false">取消</pf-button>
        </div>
      </form>
    </div>

    <div class="pf-card mb-4">
      <h3 class="m-0 mb-2 text-[14px] font-semibold">服务接入提示</h3>
      <p class="ai-hint mb-2">调用方配置 Anthropic 兼容客户端：</p>
      <pre class="pf-code m-0 text-[13px] leading-relaxed">ANTHROPIC_BASE_URL=http://svc-ai:8080/api/ai
ANTHROPIC_API_KEY=&lt;key&gt;</pre>
    </div>

    <div v-if="empty" class="pf-card">
      <pf-empty>暂无虚拟 Key。</pf-empty>
    </div>

    <div v-else class="pf-card">
      <table class="pf-table">
        <thead>
          <tr>
            <th>名称</th>
            <th>状态</th>
            <th>创建时间</th>
            <th>最近使用</th>
            <th>操作</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="k in keys" :key="k.id">
            <td>{{ k.name }}</td>
            <td>
              <span class="pf-dot" :data-tone="k.enabled ? 'ok' : 'danger'">
                {{ k.enabled ? "启用" : "停用" }}
              </span>
            </td>
            <td class="pf-muted">{{ formatAbs(k.createdAt) }}</td>
            <td class="pf-muted">{{ k.lastUsedAt ? formatAbs(k.lastUsedAt) : "从未使用" }}</td>
            <td class="whitespace-nowrap space-x-1.5">
              <pf-button variant="default" size="sm" @click="toggleEnabled(k)">
                {{ k.enabled ? "停用" : "启用" }}
              </pf-button>
              <pf-button variant="danger" size="sm" @click="remove(k)">删除</pf-button>
            </td>
          </tr>
        </tbody>
      </table>
    </div>
  </div>
</template>
