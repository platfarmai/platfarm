<script setup>
import { ref, computed, watch } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({ authenticated: false, isAdmin: false }) },
  users: { type: Array, default: () => [] },
  total: { type: Number, default: 0 },
  filters: { type: Object, default: () => ({ q: "", limit: 20, offset: 0 }) },
  flash: { type: Object, default: () => ({}) },
  errors: { type: Object, default: () => ({}) },
});

const consoleBase = "/api/users/console";
const apiBase = "/api/users";

const isAdmin = computed(() => !!props.auth?.isAdmin);
const tab = ref(props.auth?.isAdmin ? "directory" : "password");
const saving = ref(false);
const form = ref({ username: "", role: "user" });
const pw = ref({ old: "", neo: "" });
const localErr = ref("");
const localOk = ref("");
const dismissedCred = ref(false);

const q = ref(props.filters?.q || "");
const limit = computed(() => Number(props.filters?.limit) || 20);
const offset = computed(() => Number(props.filters?.offset) || 0);
let searchTimer = null;

watch(
  () => props.filters?.q,
  (next) => {
    q.value = next || "";
  }
);
watch(
  () => props.flash?.newCred,
  (cred) => {
    if (cred) dismissedCred.value = false;
  }
);

const activeUsersCount = computed(() => props.users.filter((u) => u.status === 1).length);
const newCred = computed(() => (dismissedCred.value ? null : props.flash?.newCred || null));
const alertErr = computed(() => localErr.value || props.flash?.error || "");
const alertOk = computed(() => localOk.value || props.flash?.success || "");

function showErr(msg) {
  localErr.value = msg;
  setTimeout(() => {
    if (localErr.value === msg) localErr.value = "";
  }, 5000);
}

function reloadUsers(nextOffset = offset.value) {
  const query = {
    limit: limit.value,
    offset: nextOffset,
  };
  if (q.value.trim()) query.q = q.value.trim();
  router.get(consoleBase, query, {
    preserveState: true,
    preserveScroll: true,
    only: ["users", "total", "filters", "flash"],
  });
}

function onSearch() {
  clearTimeout(searchTimer);
  searchTimer = setTimeout(() => {
    reloadUsers(0);
  }, 300);
}

function onPageChange(e) {
  const nextOffset = e?.detail?.offset ?? 0;
  reloadUsers(nextOffset);
}

function create() {
  localErr.value = "";
  const username = form.value.username.trim();
  if (!username) {
    showErr("用户名必填");
    return;
  }
  saving.value = true;
  dismissedCred.value = false;
  router.post(
    apiBase,
    { username, role: form.value.role },
    {
      preserveScroll: true,
      onSuccess: () => {
        tab.value = "directory";
        form.value = { username: "", role: "user" };
      },
      onFinish: () => {
        saving.value = false;
      },
    }
  );
}

function setRole(u, role) {
  router.patch(`${apiBase}/${u.id}`, { role }, { preserveScroll: true });
}

function setStatus(u, status) {
  router.patch(`${apiBase}/${u.id}`, { status }, { preserveScroll: true });
}

async function reset(u) {
  const msg = `重置 ${u.username} 的密码？旧密码立即失效。`;
  const ok =
    typeof pfConfirm === "function"
      ? await pfConfirm(msg, { danger: true })
      : window.confirm(msg);
  if (!ok) return;
  dismissedCred.value = false;
  router.post(`${apiBase}/${u.id}/reset-password`, {}, { preserveScroll: true });
}

function changeOwn() {
  localErr.value = "";
  if (!pw.value.neo) {
    showErr("新密码必填");
    return;
  }
  router.post(
    `${apiBase}/change-password`,
    { oldPassword: pw.value.old, newPassword: pw.value.neo },
    {
      preserveScroll: true,
      onSuccess: () => {
        pw.value = { old: "", neo: "" };
        localOk.value = "密码已修改，请用新密码重新登录";
        setTimeout(() => {
          window.location.href = "/platform/console/";
        }, 1500);
      },
    }
  );
}
</script>

<template>
  <div>
    <pf-topbar title="PlatFarm 用户管理">
      <span v-if="auth?.username" class="pf-muted text-[13px] mr-2">
        {{ auth.username }}
        <pf-badge v-if="isAdmin" tone="info">admin</pf-badge>
      </span>
      <pf-theme-toggle></pf-theme-toggle>
      <pf-button v-if="isAdmin" variant="default" size="sm" @click="reloadUsers(offset)">刷新</pf-button>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="alertErr" tone="danger">{{ alertErr }}</pf-alert>
      <pf-alert v-if="alertOk" tone="ok">{{ alertOk }}</pf-alert>

      <div v-if="newCred" class="pf-card flex flex-col gap-3">
        <pf-secret label="用户名">{{ newCred.username || "#" + newCred.id }}</pf-secret>
        <pf-secret label="初始密码（只显示一次，请立即复制）">{{ newCred.password }}</pf-secret>
        <div class="pf-toolbar">
          <pf-button variant="default" size="sm" @click="dismissedCred = true">我已保存</pf-button>
        </div>
      </div>

      <!-- 多列 KPI 数据卡 -->
      <div class="pf-kpi-grid">
        <div class="pf-kpi">
          <div class="pf-kpi-label">平台用户总数</div>
          <div class="pf-kpi-value">{{ total }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">本页启用 / 展示</div>
          <div class="pf-kpi-value text-emerald-600">{{ activeUsersCount }} / {{ users.length }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">当前登录账号</div>
          <div class="pf-kpi-value text-[18px]">{{ auth?.username || "—" }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">管理权限</div>
          <div class="mt-1">
            <pf-badge :tone="isAdmin ? 'info' : 'default'">{{ isAdmin ? "平台管理员" : "普通成员" }}</pf-badge>
          </div>
        </div>
      </div>

      <!-- 主 Tab 切换 -->
      <div class="pf-tabs" role="tablist">
        <button
          v-if="isAdmin"
          type="button"
          class="pf-tab"
          :class="{ 'is-active': tab === 'directory' }"
          @click="tab = 'directory'"
        >
          用户目录 ({{ total }})
        </button>
        <button
          v-if="isAdmin"
          type="button"
          class="pf-tab"
          :class="{ 'is-active': tab === 'create' }"
          @click="tab = 'create'"
        >
          新建用户
        </button>
        <button
          type="button"
          class="pf-tab"
          :class="{ 'is-active': tab === 'password' }"
          @click="tab = 'password'"
        >
          修改我的密码
        </button>
      </div>

      <!-- Tab 1: 用户目录（一屏限高滚动） -->
      <div v-if="isAdmin && tab === 'directory'" class="pf-card flex flex-col gap-3">
        <div class="pf-toolbar">
          <input v-model="q" class="w-56" @input="onSearch" placeholder="搜索用户名…" />
          <pf-pager
            class="ml-auto"
            :total="total"
            :limit="limit"
            :offset="offset"
            @pf-change="onPageChange"
          ></pf-pager>
        </div>

        <div class="pf-table-scroll">
          <table class="pf-table">
            <thead>
              <tr>
                <th>ID</th>
                <th>用户名</th>
                <th>平台角色</th>
                <th>状态</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="u in users" :key="u.id">
                <td class="pf-muted">#{{ u.id }}</td>
                <td class="font-medium">{{ u.username }}</td>
                <td>
                  <select class="w-32" :value="u.role" @change="(e) => setRole(u, e.target.value)">
                    <option value="user">user</option>
                    <option value="admin">admin</option>
                  </select>
                </td>
                <td>
                  <span class="pf-dot" :data-tone="u.status === 1 ? 'ok' : 'danger'">
                    {{ u.status === 1 ? "启用" : "停用" }}
                  </span>
                </td>
                <td class="whitespace-nowrap space-x-1.5">
                  <pf-button v-if="u.status === 1" variant="default" size="sm" @click="setStatus(u, 0)">停用</pf-button>
                  <pf-button v-else variant="default" size="sm" @click="setStatus(u, 1)">启用</pf-button>
                  <pf-button variant="danger" size="sm" @click="reset(u)">重置密码</pf-button>
                </td>
              </tr>
              <tr v-if="!users.length">
                <td colspan="5"><span class="pf-muted">（无匹配用户）</span></td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- Tab 2: 新建用户 -->
      <div v-if="isAdmin && tab === 'create'" class="pf-card">
        <h3 class="m-0 mb-3 text-[15px] font-semibold">新建平台用户</h3>
        <form class="pf-form max-w-md" @submit.prevent="create">
          <div class="pf-field">
            <label for="u-username">用户名</label>
            <input id="u-username" v-model="form.username" placeholder="输入用户名" />
          </div>
          <div class="pf-field">
            <label for="u-role">平台角色</label>
            <select id="u-role" v-model="form.role">
              <option value="user">user</option>
              <option value="admin">admin</option>
            </select>
          </div>
          <div class="pf-toolbar">
            <pf-button variant="primary" :loading="saving || undefined" @click="create">创建用户</pf-button>
            <pf-button variant="ghost" @click="tab = 'directory'">返回目录</pf-button>
          </div>
        </form>
      </div>

      <!-- Tab 3: 修改我的密码 -->
      <section v-if="tab === 'password'" class="pf-card">
        <h3 class="m-0 mb-3 text-[15px] font-semibold">修改我的密码</h3>
        <form class="pf-form max-w-md" @submit.prevent="changeOwn">
          <div class="pf-field">
            <label for="pw-old">旧密码</label>
            <input id="pw-old" v-model="pw.old" type="password" placeholder="请输入当前密码" />
          </div>
          <div class="pf-field">
            <label for="pw-neo">新密码</label>
            <input id="pw-neo" v-model="pw.neo" type="password" placeholder="请输入新密码" />
          </div>
          <div class="pf-toolbar">
            <pf-button variant="primary" @click="changeOwn">修改密码</pf-button>
            <span class="pf-muted text-[12px]">修改后当前登录失效，需重新登录。</span>
          </div>
        </form>
      </section>
    </div>
  </div>
</template>
