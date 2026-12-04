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

const creating = ref(false);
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

const isAdmin = computed(() => !!props.auth?.isAdmin);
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
        creating.value = false;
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
      <pf-button v-if="isAdmin" variant="primary" size="sm" @click="creating = !creating">
        {{ creating ? "收起表单" : "新建用户" }}
      </pf-button>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="alertErr" tone="danger" class="mb-3">{{ alertErr }}</pf-alert>
      <pf-alert v-if="alertOk" tone="ok" class="mb-3">{{ alertOk }}</pf-alert>

      <div v-if="newCred" class="my-4 flex flex-col gap-3">
        <pf-secret label="用户名">{{ newCred.username || "#" + newCred.id }}</pf-secret>
        <pf-secret label="初始密码（只显示一次，请立即复制）">{{ newCred.password }}</pf-secret>
        <div class="pf-toolbar">
          <pf-button variant="default" size="sm" @click="dismissedCred = true">我已保存</pf-button>
        </div>
      </div>

      <div v-if="creating && isAdmin" class="pf-card my-4">
        <form class="pf-form" @submit.prevent="create">
          <div class="pf-field">
            <label for="u-username">用户名</label>
            <input id="u-username" v-model="form.username" placeholder="用户名" />
          </div>
          <div class="pf-field">
            <label for="u-role">平台角色</label>
            <select id="u-role" v-model="form.role">
              <option value="user">user</option>
              <option value="admin">admin</option>
            </select>
          </div>
          <div class="pf-toolbar">
            <pf-button variant="primary" :loading="saving || undefined" @click="create">创建</pf-button>
            <pf-button variant="ghost" @click="creating = false">取消</pf-button>
          </div>
        </form>
      </div>

      <div v-if="isAdmin" class="pf-card flex flex-col gap-3">
        <div class="pf-toolbar">
          <div class="pf-field w-60">
            <input v-model="q" @input="onSearch" placeholder="搜索用户名…" />
          </div>
          <pf-pager
            class="ml-auto"
            :total="total"
            :limit="limit"
            :offset="offset"
            @pf-change="onPageChange"
          ></pf-pager>
        </div>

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
              <td>{{ u.id }}</td>
              <td>{{ u.username }}</td>
              <td>
                <div class="pf-field">
                  <select :value="u.role" @change="(e) => setRole(u, e.target.value)">
                    <option value="user">user</option>
                    <option value="admin">admin</option>
                  </select>
                </div>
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
      <p v-else class="pf-muted">你不是平台管理员，仅可修改自己的密码。</p>

      <section class="pf-card mt-6">
        <h3 class="m-0 mb-3 text-[16px] font-semibold">修改我的密码</h3>
        <form class="pf-form max-w-80" @submit.prevent="changeOwn">
          <div class="pf-field">
            <label for="pw-old">旧密码</label>
            <input id="pw-old" v-model="pw.old" type="password" placeholder="旧密码" />
          </div>
          <div class="pf-field">
            <label for="pw-neo">新密码</label>
            <input id="pw-neo" v-model="pw.neo" type="password" placeholder="新密码" />
          </div>
          <div class="pf-toolbar">
            <pf-button variant="primary" @click="changeOwn">修改密码</pf-button>
            <span class="pf-muted">修改后当前登录失效，需重新登录。</span>
          </div>
        </form>
      </section>
    </div>
  </div>
</template>
