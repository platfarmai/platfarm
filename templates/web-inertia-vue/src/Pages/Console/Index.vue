<script setup>
import { ref, computed } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({}) },
  items: { type: Array, default: () => [] },
  flash: { type: Object, default: () => ({}) },
  errors: { type: Object, default: () => ({}) },
});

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
      <pf-alert v-if="flashError" tone="danger" class="mb-4">{{ flashError }}</pf-alert>
      <pf-alert v-if="flashSuccess" tone="ok" class="mb-4">{{ flashSuccess }}</pf-alert>

      <div class="pf-card mb-4">
        <h2 class="m-0 mb-3 text-[16px] font-semibold">新增示例条目</h2>
        <form class="pf-form max-w-md" @submit.prevent="createItem">
          <div class="pf-field">
            <label for="item-title">名称</label>
            <input id="item-title" v-model="title" placeholder="输入条目名称…" />
            <span v-if="errors?.title" class="text-[12px] text-red-600">{{ errors.title }}</span>
          </div>
          <div class="pf-toolbar">
            <pf-button variant="primary" :loading="submitting || undefined" @click="createItem">保存</pf-button>
          </div>
        </form>
      </div>

      <div class="pf-card flex flex-col gap-3">
        <h2 class="m-0 text-[16px] font-semibold">条目列表</h2>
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
              <td>{{ item.id }}</td>
              <td>{{ item.title }}</td>
              <td class="pf-muted">{{ item.createdAt }}</td>
            </tr>
            <tr v-if="!items.length">
              <td colspan="3"><span class="pf-muted">（暂无数据）</span></td>
            </tr>
          </tbody>
        </table>
      </div>
    </div>
  </div>
</template>
