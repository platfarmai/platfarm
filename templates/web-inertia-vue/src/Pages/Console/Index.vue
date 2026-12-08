<script setup>
import { ref, computed } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({}) },
  items: { type: Array, default: () => [] },
  flash: { type: Object, default: () => ({}) },
  errors: { type: Object, default: () => ({}) },
});

const tab = ref("list");
const title = ref("");
const submitting = ref(false);

const flashSuccess = computed(() => props.flash?.success || "");
const flashError = computed(() => props.flash?.error || "");

function refresh() {
  router.reload({ only: ["items"] });
}

function createItem() {
  if (!title.value.trim()) return;
  submitting.value = true;
  router.post(
    "/api/hello/console/items",
    { title: title.value.trim() },
    {
      preserveScroll: true,
      onSuccess: () => {
        title.value = "";
        tab.value = "list";
      },
      onFinish: () => {
        submitting.value = false;
      },
    }
  );
}
</script>

<template>
  <div>
    <pf-topbar title="svc-hello 管理台">
      <span v-if="auth?.username" class="pf-muted text-[13px] mr-2">
        {{ auth.username }}
        <pf-badge v-if="auth.role === 'admin'" tone="info">admin</pf-badge>
      </span>
      <pf-theme-toggle></pf-theme-toggle>
      <pf-button variant="default" size="sm" @click="refresh">刷新</pf-button>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="flashError" tone="danger">{{ flashError }}</pf-alert>
      <pf-alert v-if="flashSuccess" tone="ok">{{ flashSuccess }}</pf-alert>

      <!-- 多列自适应 KPI 数据卡（严禁单指标占满整行） -->
      <div class="pf-kpi-grid">
        <div class="pf-kpi">
          <div class="pf-kpi-label">条目总数</div>
          <div class="pf-kpi-value">{{ items.length }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">当前登录账号</div>
          <div class="pf-kpi-value text-[18px]">{{ auth?.username || "访客" }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">账号角色</div>
          <div class="mt-1">
            <pf-badge :tone="auth?.role === 'admin' ? 'info' : 'default'">{{ auth?.role || "guest" }}</pf-badge>
          </div>
        </div>
      </div>

      <!-- 统一主 Tab 选项卡条 -->
      <div class="pf-tabs" role="tablist">
        <button type="button" class="pf-tab" :class="{ 'is-active': tab === 'list' }" @click="tab = 'list'">
          条目列表 ({{ items.length }})
        </button>
        <button type="button" class="pf-tab" :class="{ 'is-active': tab === 'create' }" @click="tab = 'create'">
          新增条目
        </button>
      </div>

      <!-- Tab 1: 一屏限高滚动表格 -->
      <div v-if="tab === 'list'" class="pf-card flex flex-col gap-3">
        <div class="flex items-center justify-between gap-2">
          <h2 class="m-0 text-[15px] font-semibold">条目列表</h2>
          <pf-button variant="primary" size="sm" @click="tab = 'create'">新增条目</pf-button>
        </div>
        <div class="pf-table-scroll">
          <table class="pf-table">
            <thead>
              <tr>
                <th>ID</th>
                <th>名称</th>
                <th>创建时间</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="item in items" :key="item.id">
                <td class="pf-muted">#{{ item.id }}</td>
                <td class="font-medium">{{ item.title }}</td>
                <td class="pf-muted whitespace-nowrap">{{ item.createdAt }}</td>
              </tr>
              <tr v-if="!items.length">
                <td colspan="3"><span class="pf-muted">（暂无数据）</span></td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- Tab 2: 新增表单 -->
      <div v-if="tab === 'create'" class="pf-card">
        <h2 class="m-0 mb-3 text-[15px] font-semibold">新增示例条目</h2>
        <form class="pf-form max-w-md" @submit.prevent="createItem">
          <div class="pf-field">
            <label for="item-title">名称</label>
            <input id="item-title" v-model="title" placeholder="输入条目名称…" />
            <span v-if="errors?.title" class="text-[12px] text-rose-600">{{ errors.title }}</span>
          </div>
          <div class="pf-toolbar">
            <pf-button variant="primary" :loading="submitting || undefined" @click="createItem">保存</pf-button>
            <pf-button variant="ghost" @click="tab = 'list'">返回列表</pf-button>
          </div>
        </form>
      </div>
    </div>
  </div>
</template>
