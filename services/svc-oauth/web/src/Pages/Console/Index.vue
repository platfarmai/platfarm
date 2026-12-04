<script setup>
import { computed, reactive, ref, watch } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({}) },
  selfUrl: { type: String, default: "http://localhost:18000" },
  hasProxy: { type: Boolean, default: false },
  providers: { type: Array, default: () => [] },
});

const tab = ref("presets");
const notice = ref("");
const errorMsg = ref("");
const savingId = ref("");

// Local editable clones for preset cards
const presetForms = reactive({});

function syncPresetForms(list) {
  for (const p of list || []) {
    if (!p.builtin) continue;
    presetForms[p.id] = {
      id: p.id,
      driver: p.driver,
      displayName: p.displayName,
      icon: p.icon,
      enabled: Boolean(p.enabled),
      clientId: p.clientId || "",
      clientSecret: "",
      hasSecret: Boolean(p.hasSecret),
      callbackUrl: p.callbackUrl || `${props.selfUrl}/api/oauth/${p.id}/callback`,
      scopes: p.scopes || "",
      useProxy: p.useProxy || "auto",
    };
  }
}

watch(
  () => props.providers,
  (val) => syncPresetForms(val),
  { immediate: true }
);

const builtinList = computed(() =>
  (props.providers || []).filter((p) => p.builtin).map((p) => presetForms[p.id] || p)
);
const customList = computed(() => (props.providers || []).filter((p) => !p.builtin));

const customForm = reactive({
  id: "",
  driver: "oidc",
  displayName: "",
  enabled: true,
  clientId: "",
  clientSecret: "",
  scopes: "openid profile email",
  issuerUrl: "",
  authUrl: "",
  tokenUrl: "",
  userInfoUrl: "",
  idField: "sub,id",
  nameField: "name,global_name,username,login",
  emailField: "email",
  useProxy: "auto",
  authStyle: "post",
  editingExisting: false,
});

function resetCustomForm() {
  customForm.id = "";
  customForm.driver = "oidc";
  customForm.displayName = "";
  customForm.enabled = true;
  customForm.clientId = "";
  customForm.clientSecret = "";
  customForm.scopes = "openid profile email";
  customForm.issuerUrl = "";
  customForm.authUrl = "";
  customForm.tokenUrl = "";
  customForm.userInfoUrl = "";
  customForm.idField = "sub,id";
  customForm.nameField = "name,global_name,username,login";
  customForm.emailField = "email";
  customForm.useProxy = "auto";
  customForm.authStyle = "post";
  customForm.editingExisting = false;
}

function editCustom(p) {
  customForm.id = p.id;
  customForm.driver = p.driver || "oauth2";
  customForm.displayName = p.displayName || p.id;
  customForm.enabled = Boolean(p.enabled);
  customForm.clientId = p.clientId || "";
  customForm.clientSecret = "";
  customForm.scopes = p.scopes || "";
  customForm.issuerUrl = p.issuerUrl || "";
  customForm.authUrl = p.authUrl || "";
  customForm.tokenUrl = p.tokenUrl || "";
  customForm.userInfoUrl = p.userInfoUrl || "";
  customForm.idField = p.idField || "sub,id";
  customForm.nameField = p.nameField || "name,username";
  customForm.emailField = p.emailField || "email";
  customForm.useProxy = p.useProxy || "auto";
  customForm.authStyle = p.authStyle || "post";
  customForm.editingExisting = true;
  tab.value = "custom";
}

function flashOk(msg) {
  notice.value = msg;
  errorMsg.value = "";
  setTimeout(() => {
    if (notice.value === msg) notice.value = "";
  }, 3000);
}

async function copyText(text) {
  try {
    await navigator.clipboard.writeText(text);
    flashOk(`已复制：${text}`);
  } catch {
    flashOk(text);
  }
}

function reloadProviders() {
  router.reload({ only: ["providers"] });
}

async function savePreset(item) {
  savingId.value = item.id;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/oauth/admin/providers/${encodeURIComponent(item.id)}`, {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        driver: item.driver,
        displayName: item.displayName,
        icon: item.icon,
        enabled: item.enabled,
        clientId: item.clientId,
        clientSecret: item.clientSecret,
        scopes: item.scopes,
        useProxy: item.useProxy,
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    item.clientSecret = "";
    flashOk(`已保存 ${item.displayName} 登录配置`);
    reloadProviders();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    savingId.value = "";
  }
}

async function saveCustom() {
  const id = customForm.id.trim().toLowerCase();
  if (!id) {
    errorMsg.value = "请填写渠道标识（如 linuxdo、twitch、gitlab）";
    return;
  }
  savingId.value = id;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/oauth/admin/providers/${encodeURIComponent(id)}`, {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        driver: customForm.driver,
        displayName: customForm.displayName || id,
        icon: customForm.driver,
        enabled: customForm.enabled,
        clientId: customForm.clientId,
        clientSecret: customForm.clientSecret,
        scopes: customForm.scopes,
        issuerUrl: customForm.issuerUrl,
        authUrl: customForm.authUrl,
        tokenUrl: customForm.tokenUrl,
        userInfoUrl: customForm.userInfoUrl,
        idField: customForm.idField,
        nameField: customForm.nameField,
        emailField: customForm.emailField,
        useProxy: customForm.useProxy,
        authStyle: customForm.authStyle,
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已保存自定义渠道 ${id}`);
    resetCustomForm();
    reloadProviders();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    savingId.value = "";
  }
}

async function removeCustom(id) {
  if (!confirm(`确定删除自定义登录渠道 ${id} 吗？`)) return;
  try {
    const res = await fetch(`/api/oauth/admin/providers/${encodeURIComponent(id)}`, {
      method: "DELETE",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已删除 ${id}`);
    reloadProviders();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  }
}
</script>

<template>
  <div>
    <pf-topbar title="第三方与 OIDC 登录中心 (svc-oauth)">
      <span class="pf-muted text-[12px] mr-2">
        出网代理：
        <pf-badge :tone="hasProxy ? 'ok' : 'default'">
          {{ hasProxy ? "已接入 PF_OUTBOUND_PROXY" : "直连模式" }}
        </pf-badge>
      </span>
      <pf-theme-toggle></pf-theme-toggle>
      <pf-button variant="default" size="sm" @click="reloadProviders">刷新</pf-button>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="auth?.role !== 'admin'" tone="warn" class="mb-4">
        请使用平台管理员账号在控制台壳（<code>/platform/console/</code>）内打开本页面以查看和修改渠道密钥。
      </pf-alert>

      <pf-alert v-if="errorMsg" tone="danger" class="mb-4">{{ errorMsg }}</pf-alert>
      <pf-alert v-if="notice" tone="ok" class="mb-4">{{ notice }}</pf-alert>

      <!-- Tabs -->
      <div class="pf-toolbar mb-4">
        <pf-button
          :variant="tab === 'presets' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'presets'"
        >
          主流预设渠道 (Google / Discord / GitHub / 微信 / 飞书)
        </pf-button>
        <pf-button
          :variant="tab === 'custom' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'custom'"
        >
          自定义 OAuth2 / OIDC 渠道 ({{ customList.length }})
        </pf-button>
        <pf-button
          :variant="tab === 'guide' ? 'primary' : 'default'"
          size="sm"
          @click="tab = 'guide'"
        >
          前端零耦合接入代码
        </pf-button>
      </div>

      <!-- Tab 1: Built-in Presets -->
      <div v-if="tab === 'presets'" class="grid grid-cols-1 md:grid-cols-2 gap-4">
        <div v-for="p in builtinList" :key="p.id" class="pf-card flex flex-col gap-3">
          <div class="flex items-center justify-between">
            <div class="flex items-center gap-2">
              <strong class="text-[16px]">{{ p.displayName }}</strong>
              <pf-badge tone="info">{{ p.id }}</pf-badge>
              <pf-badge :tone="p.enabled && p.hasSecret ? 'ok' : 'default'">
                {{ p.enabled && p.hasSecret ? "已启用" : "未启用" }}
              </pf-badge>
            </div>
            <label class="flex items-center gap-1 text-[13px] cursor-pointer">
              <input v-model="p.enabled" type="checkbox" />
              <span>启用渠道</span>
            </label>
          </div>

          <div class="text-[12px] pf-muted flex items-center justify-between gap-2 bg-slate-500/10 p-2 rounded">
            <span class="truncate">回调地址：<code>{{ p.callbackUrl }}</code></span>
            <pf-button size="sm" variant="default" @click="copyText(p.callbackUrl)">
              复制回调
            </pf-button>
          </div>

          <div class="pf-form">
            <div class="pf-field">
              <label>Client ID / AppID</label>
              <input v-model="p.clientId" placeholder="填写开放平台 Client ID 或 AppID" />
            </div>
            <div class="pf-field">
              <label>
                Client Secret / AppSecret
                <span v-if="p.hasSecret" class="pf-muted text-[12px]">
                  （已加密保存，留空则保持原密钥不变）
                </span>
              </label>
              <input
                v-model="p.clientSecret"
                type="password"
                :placeholder="p.hasSecret ? '••••••••••••（留空保持不变）' : '填写密钥，将以 AES-256-GCM 加密落库'"
              />
            </div>
            <div class="grid grid-cols-2 gap-3">
              <div class="pf-field">
                <label>Scopes</label>
                <input v-model="p.scopes" />
              </div>
              <div class="pf-field">
                <label>出网策略</label>
                <select v-model="p.useProxy">
                  <option value="auto">智能分流 (海外走代理/国内直连)</option>
                  <option value="proxy">强制走 PF_OUTBOUND_PROXY</option>
                  <option value="direct">强制直连</option>
                </select>
              </div>
            </div>
            <div class="pf-toolbar mt-1">
              <pf-button
                variant="primary"
                size="sm"
                :loading="savingId === p.id || undefined"
                @click="savePreset(p)"
              >
                保存 {{ p.displayName }}
              </pf-button>
            </div>
          </div>
        </div>
      </div>

      <!-- Tab 2: Custom OAuth2 / OIDC -->
      <div v-else-if="tab === 'custom'" class="flex flex-col gap-4">
        <div class="pf-card">
          <div class="flex items-center justify-between mb-3">
            <h2 class="m-0 text-[16px] font-semibold">
              {{ customForm.editingExisting ? `编辑渠道：${customForm.id}` : "新增零代码自定义 OAuth2 / OIDC 渠道" }}
            </h2>
            <pf-button v-if="customForm.editingExisting" size="sm" @click="resetCustomForm">
              取消编辑
            </pf-button>
          </div>
          <p class="pf-muted text-[13px] mt-0 mb-3">
            适用于接入任意第三方登录平台（如 <strong>Twitch、LinuxDo、GitLab、Apple、X、Keycloak、Okta、企业自建 SSO</strong>），保存后立即可通过
            <code>/api/oauth/&lt;标识&gt;/authorize</code> 发起登录，无需改动任何服务端代码。
          </p>

          <form class="pf-form" @submit.prevent="saveCustom">
            <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
              <div class="pf-field">
                <label>渠道唯一标识 (Slug)</label>
                <input
                  v-model="customForm.id"
                  :disabled="customForm.editingExisting"
                  placeholder="如 linuxdo / twitch / gitlab"
                />
              </div>
              <div class="pf-field">
                <label>按钮展示名称</label>
                <input v-model="customForm.displayName" placeholder="如 LinuxDo 社区 / Twitch" />
              </div>
              <div class="pf-field">
                <label>协议类型</label>
                <select v-model="customForm.driver">
                  <option value="oidc">标准 OIDC (自动发现 /.well-known)</option>
                  <option value="oauth2">通用 OAuth2 (手动填写三要素端点)</option>
                </select>
              </div>
            </div>

            <div class="grid grid-cols-1 md:grid-cols-2 gap-3">
              <div class="pf-field">
                <label>Client ID</label>
                <input v-model="customForm.clientId" placeholder="OAuth Client ID" />
              </div>
              <div class="pf-field">
                <label>Client Secret</label>
                <input
                  v-model="customForm.clientSecret"
                  type="password"
                  :placeholder="customForm.editingExisting ? '留空则保持原加密密钥不变' : 'OAuth Client Secret'"
                />
              </div>
            </div>

            <div v-if="customForm.driver === 'oidc'" class="pf-field">
              <label>OIDC Issuer URL（自动拉取 authorization / token / userinfo 端点）</label>
              <input
                v-model="customForm.issuerUrl"
                placeholder="如 https://sso.example.com/realms/master"
              />
            </div>

            <div v-else class="grid grid-cols-1 md:grid-cols-3 gap-3">
              <div class="pf-field">
                <label>Authorize URL</label>
                <input
                  v-model="customForm.authUrl"
                  placeholder="https://connect.linux.do/oauth2/authorize"
                />
              </div>
              <div class="pf-field">
                <label>Token URL</label>
                <input
                  v-model="customForm.tokenUrl"
                  placeholder="https://connect.linux.do/oauth2/token"
                />
              </div>
              <div class="pf-field">
                <label>UserInfo URL</label>
                <input
                  v-model="customForm.userInfoUrl"
                  placeholder="https://connect.linux.do/api/user"
                />
              </div>
            </div>

            <div class="grid grid-cols-1 md:grid-cols-4 gap-3">
              <div class="pf-field">
                <label>Scopes</label>
                <input v-model="customForm.scopes" placeholder="openid profile email" />
              </div>
              <div class="pf-field">
                <label>用户 ID 字段路径</label>
                <input v-model="customForm.idField" placeholder="sub,id,data.id" />
              </div>
              <div class="pf-field">
                <label>昵称字段路径</label>
                <input v-model="customForm.nameField" placeholder="name,username,login" />
              </div>
              <div class="pf-field">
                <label>Token 换取鉴权方式</label>
                <select v-model="customForm.authStyle">
                  <option value="post">Body 参数 (client_secret_post)</option>
                  <option value="basic">HTTP Basic Auth (client_secret_basic)</option>
                </select>
              </div>
            </div>

            <div class="pf-toolbar">
              <label class="flex items-center gap-1 text-[13px] mr-3 cursor-pointer">
                <input v-model="customForm.enabled" type="checkbox" />
                <span>立即启用</span>
              </label>
              <select v-model="customForm.useProxy" class="mr-3">
                <option value="auto">智能出网分流</option>
                <option value="proxy">强制走代理</option>
                <option value="direct">强制直连</option>
              </select>
              <pf-button variant="primary" @click="saveCustom">保存自定义渠道</pf-button>
            </div>
          </form>
        </div>

        <div class="pf-card">
          <h3 class="m-0 mb-3 text-[15px] font-semibold">已创建的自定义渠道</h3>
          <table class="pf-table">
            <thead>
              <tr>
                <th>标识</th>
                <th>名称</th>
                <th>协议</th>
                <th>回调地址</th>
                <th>状态</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="c in customList" :key="c.id">
                <td><code>{{ c.id }}</code></td>
                <td>{{ c.displayName }}</td>
                <td><pf-badge tone="info">{{ c.driver }}</pf-badge></td>
                <td>
                  <code class="text-[12px]">{{ c.callbackUrl }}</code>
                </td>
                <td>
                  <pf-badge :tone="c.enabled && c.hasSecret ? 'ok' : 'default'">
                    {{ c.enabled && c.hasSecret ? "已启用" : "未启用" }}
                  </pf-badge>
                </td>
                <td class="flex gap-2">
                  <pf-button size="sm" @click="copyText(c.callbackUrl)">复制回调</pf-button>
                  <pf-button size="sm" @click="editCustom(c)">编辑</pf-button>
                  <pf-button size="sm" variant="danger" @click="removeCustom(c.id)">删除</pf-button>
                </td>
              </tr>
              <tr v-if="!customList.length">
                <td colspan="6"><span class="pf-muted">暂无自定义渠道</span></td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- Tab 3: Frontend Integration Guide -->
      <div v-else class="pf-card">
        <h2 class="m-0 mb-2 text-[16px] font-semibold">业务前端动态渲染第三方登录按钮示例</h2>
        <p class="pf-muted text-[13px] mt-0 mb-3">
          任何挂在 PlatFarm 上的业务项目，都可以通过公开接口
          <code>GET /api/oauth/providers</code> 自动获取后台已启用的渠道，无需在前端写死渠道列表：
        </p>
        <pre class="p-3 rounded bg-slate-900 text-slate-100 text-[12.5px] overflow-x-auto">// 1. 登录页加载当前已启用的渠道（例如返回 google, discord, github...）
const { providers } = await fetch("/api/oauth/providers").then((r) => r.json());

// 2. 点击任意渠道按钮发起跳转（return_to 传站内回调路由，自动防开放重定向）
function loginWith(providerId) {
  window.location.href = `/api/oauth/${providerId}/authorize?return_to=${encodeURIComponent("/oauth-callback")}`;
}

// 3. 在 /oauth-callback 页面用一次性 oauth_code 换取平台标准 RS256 JWT 对
const code = new URLSearchParams(location.search).get("oauth_code");
if (code) {
  const tokens = await fetch("/api/oauth/exchange", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ code }),
  }).then((r) => r.json());
  // tokens => { accessToken, refreshToken, expiresIn, ... }
}</pre>
      </div>
    </div>
  </div>
</template>
