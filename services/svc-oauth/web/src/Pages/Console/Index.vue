<script setup>
import { computed, reactive, ref, watch } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  auth: { type: Object, default: () => ({}) },
  selfUrl: { type: String, default: "http://localhost:18000" },
  hasProxy: { type: Boolean, default: false },
  providers: { type: Array, default: () => [] },
  clients: { type: Array, default: () => [] },
});

const tab = ref("presets");
const activePresetId = ref("google");
const sdkLang = ref("node");
const notice = ref("");
const errorMsg = ref("");
const revealedSecret = ref("");
const revealedClient = ref("");
const savingId = ref("");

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
const activePreset = computed(() => {
  const list = builtinList.value;
  if (!list.length) return null;
  return list.find((p) => p.id === activePresetId.value) || list[0];
});
const enabledBuiltinCount = computed(() =>
  builtinList.value.filter((p) => p.enabled && p.hasSecret).length
);
const customList = computed(() => (props.providers || []).filter((p) => !p.builtin));

const presetMeta = {
  google: { badge: "G", bg: "#ffffff", fg: "#111827", hint: "Google Cloud Console → APIs & Services → Credentials" },
  discord: { badge: "D", bg: "#5865F2", fg: "#ffffff", hint: "Discord Developer Portal → OAuth2 → Redirects" },
  x: { badge: "𝕏", bg: "#0f1419", fg: "#ffffff", hint: "X Developer Portal → User authentication settings (OAuth 2.0 + PKCE 自动启用)" },
  instagram: { badge: "IG", bg: "#E1306C", fg: "#ffffff", hint: "Meta App Dashboard → Instagram API with Instagram Login" },
  facebook: { badge: "f", bg: "#1877F2", fg: "#ffffff", hint: "Meta for Developers → Facebook Login → Settings" },
  twitch: { badge: "Tv", bg: "#9146FF", fg: "#ffffff", hint: "Twitch Developer Console → Applications" },
  github: { badge: "GH", bg: "#24292F", fg: "#ffffff", hint: "GitHub Settings → Developer settings → OAuth Apps" },
  wechat: { badge: "微", bg: "#07C160", fg: "#ffffff", hint: "微信开放平台 → 网站应用 → 授权回调域" },
  feishu: { badge: "飞", bg: "#3370FF", fg: "#ffffff", hint: "飞书开放平台 → 安全设置 → 重定向 URL" },
};

function getPresetMeta(id) {
  return presetMeta[id] || { badge: (id || "?").slice(0, 2).toUpperCase(), bg: "#334155", fg: "#ffffff", hint: "" };
}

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

// External Redirect Client Form
const clientForm = reactive({
  clientId: "",
  name: "",
  enabled: true,
  signingSecret: "",
  allowedRedirects: "",
  allowedProviders: "",
  encryptPayload: true,
  deliveryMode: "payload",
  issuePlatformUser: false,
  editingExisting: false,
});

function resetClientForm() {
  clientForm.clientId = "";
  clientForm.name = "";
  clientForm.enabled = true;
  clientForm.signingSecret = "";
  clientForm.allowedRedirects = "";
  clientForm.allowedProviders = "";
  clientForm.encryptPayload = true;
  clientForm.deliveryMode = "payload";
  clientForm.issuePlatformUser = false;
  clientForm.editingExisting = false;
}

function editClient(c) {
  clientForm.clientId = c.clientId;
  clientForm.name = c.name || c.clientId;
  clientForm.enabled = Boolean(c.enabled);
  clientForm.signingSecret = "";
  clientForm.allowedRedirects = c.allowedRedirects || "";
  clientForm.allowedProviders = c.allowedProviders || "";
  clientForm.encryptPayload = Boolean(c.encryptPayload);
  clientForm.deliveryMode = c.deliveryMode || "payload";
  clientForm.issuePlatformUser = Boolean(c.issuePlatformUser);
  clientForm.editingExisting = true;
  tab.value = "clients";
}

function flashOk(msg) {
  notice.value = msg;
  errorMsg.value = "";
  setTimeout(() => {
    if (notice.value === msg) notice.value = "";
  }, 3200);
}

async function copyText(text) {
  try {
    await navigator.clipboard.writeText(text);
    flashOk(`已复制：${text}`);
  } catch {
    flashOk(text);
  }
}

function reloadAll() {
  router.reload({ only: ["providers", "clients"] });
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
    reloadAll();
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
    reloadAll();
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
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  }
}

async function saveClient() {
  const cid = clientForm.clientId.trim().toLowerCase();
  if (!cid) {
    errorMsg.value = "请填写外部应用标识（如 shop-uk、forum-site）";
    return;
  }
  savingId.value = cid;
  errorMsg.value = "";
  try {
    const res = await fetch(`/api/oauth/admin/clients/${encodeURIComponent(cid)}`, {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        name: clientForm.name || cid,
        enabled: clientForm.enabled,
        signingSecret: clientForm.signingSecret,
        allowedRedirects: clientForm.allowedRedirects,
        allowedProviders: clientForm.allowedProviders,
        encryptPayload: clientForm.encryptPayload,
        deliveryMode: clientForm.deliveryMode,
        issuePlatformUser: clientForm.issuePlatformUser,
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    if (data.generatedSecret) {
      revealedClient.value = cid;
      revealedSecret.value = data.generatedSecret;
    }
    flashOk(`已保存外部跳转应用 ${cid}`);
    resetClientForm();
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    savingId.value = "";
  }
}

async function rotateClientSecret(cid) {
  if (!confirm(`确定为外部应用 ${cid} 轮换生成新的签名/加密密钥吗？旧密钥将立即失效。`)) return;
  try {
    const res = await fetch(`/api/oauth/admin/clients/${encodeURIComponent(cid)}/rotate-secret`, {
      method: "POST",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    revealedClient.value = cid;
    revealedSecret.value = data.generatedSecret;
    flashOk(`已轮换 ${cid} 签名密钥，请立即复制保存`);
  } catch (e) {
    errorMsg.value = e.message || String(e);
  }
}

async function removeClient(cid) {
  if (!confirm(`确定删除外部跳转应用 ${cid} 吗？`)) return;
  try {
    const res = await fetch(`/api/oauth/admin/clients/${encodeURIComponent(cid)}`, {
      method: "DELETE",
      credentials: "same-origin",
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    flashOk(`已删除 ${cid}`);
    reloadAll();
  } catch (e) {
    errorMsg.value = e.message || String(e);
  }
}

// ── Web3 Wallet Login / Bind Sandbox (EVM EIP-4361 SIWE & Solana SIWS) ──
const web3Result = ref("");
const web3Busy = ref(false);

function bytesToHex(bytes) {
  return "0x" + Array.from(new Uint8Array(bytes), (b) => b.toString(16).padStart(2, "0")).join("");
}

async function connectAndVerifyEVM(bindOnly = false) {
  if (!window.ethereum) {
    errorMsg.value = "未检测到 EVM 浏览器钱包插件（请安装 MetaMask、OKX Wallet 或 Rabby）";
    return;
  }
  web3Busy.value = true;
  errorMsg.value = "";
  try {
    const accounts = await window.ethereum.request({ method: "eth_requestAccounts" });
    const address = accounts?.[0];
    if (!address) throw new Error("未获取到钱包地址");
    const chainHex = await window.ethereum.request({ method: "eth_chainId" });
    const chainId = parseInt(chainHex, 16) || 1;

    const ch = await fetch("/api/oauth/web3/challenge", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ chainType: "evm", address, chainId }),
    }).then((r) => r.json());
    if (ch.error) throw new Error(ch.error);

    const signature = await window.ethereum.request({
      method: "personal_sign",
      params: [ch.message, address],
    });
    const endpoint = bindOnly ? "/api/oauth/web3/bind" : "/api/oauth/web3/verify";
    const ver = await fetch(endpoint, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({ nonce: ch.nonce, message: ch.message, signature }),
    }).then((r) => r.json());
    if (ver.error) throw new Error(ver.error);
    web3Result.value = JSON.stringify(ver, null, 2);
    flashOk(`✅ EVM 钱包 ${ver.address} ${bindOnly ? "绑定当前账号" : "SIWE 验签登录"}成功！`);
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    web3Busy.value = false;
  }
}

async function connectAndVerifySolana(bindOnly = false) {
  const provider = window.phantom?.solana || window.solana;
  if (!provider) {
    errorMsg.value = "未检测到 Solana 浏览器钱包插件（请安装 Phantom 或 Backpack）";
    return;
  }
  web3Busy.value = true;
  errorMsg.value = "";
  try {
    const resp = await provider.connect();
    const address = resp.publicKey.toString();
    const ch = await fetch("/api/oauth/web3/challenge", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ chainType: "solana", address }),
    }).then((r) => r.json());
    if (ch.error) throw new Error(ch.error);

    const signed = await provider.signMessage(new TextEncoder().encode(ch.message), "utf8");
    const sigBytes = signed.signature || signed;
    const endpoint = bindOnly ? "/api/oauth/web3/bind" : "/api/oauth/web3/verify";
    const ver = await fetch(endpoint, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({ nonce: ch.nonce, message: ch.message, signature: bytesToHex(sigBytes) }),
    }).then((r) => r.json());
    if (ver.error) throw new Error(ver.error);
    web3Result.value = JSON.stringify(ver, null, 2);
    flashOk(`✅ Solana 钱包 ${ver.address} ${bindOnly ? "绑定当前账号" : "SIWS 验签登录"}成功！`);
  } catch (e) {
    errorMsg.value = e.message || String(e);
  } finally {
    web3Busy.value = false;
  }
}
</script>

<template>
  <div>
    <pf-topbar title="第三方登录与外部认证跳板中心 (svc-oauth)">
      <span class="pf-muted text-[12px] mr-2">
        出网代理：
        <pf-badge :tone="hasProxy ? 'ok' : 'default'">
          {{ hasProxy ? "已接入 PF_OUTBOUND_PROXY" : "直连模式" }}
        </pf-badge>
      </span>
      <pf-theme-toggle></pf-theme-toggle>
      <pf-button variant="default" size="sm" @click="reloadAll">刷新</pf-button>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="auth?.role !== 'admin'" tone="warn" class="mb-4">
        请使用平台管理员账号在控制台壳（<code>/platform/console/</code>）内打开本页面以配置渠道与外部回调密钥。
      </pf-alert>

      <pf-alert v-if="errorMsg" tone="danger" class="mb-4">{{ errorMsg }}</pf-alert>
      <pf-alert v-if="notice" tone="ok" class="mb-4">{{ notice }}</pf-alert>

      <!-- One-time Secret Reveal Box -->
      <div
        v-if="revealedSecret"
        class="pf-card mb-4 border-2 border-amber-500/60 flex flex-col gap-2"
      >
        <div class="flex items-center justify-between">
          <strong>🔑 外部应用 <code>{{ revealedClient }}</code> 的 HMAC + AES-256-GCM 共享密钥（仅本次明文显示）</strong>
          <div class="flex gap-2">
            <pf-button size="sm" variant="primary" @click="copyText(revealedSecret)">
              复制密钥
            </pf-button>
            <pf-button size="sm" @click="revealedSecret = ''">我已保存，关闭</pf-button>
          </div>
        </div>
        <code class="p-2 rounded bg-slate-900 text-emerald-400 text-[13px] break-all">{{
          revealedSecret
        }}</code>
      </div>

      <!-- KPI Overview -->
      <div class="pf-kpi-grid">
        <div class="pf-kpi">
          <div class="pf-kpi-label">主流预设渠道</div>
          <div class="pf-kpi-value text-emerald-600">{{ enabledBuiltinCount }} / {{ builtinList.length }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">自定义 OAuth2 / OIDC</div>
          <div class="pf-kpi-value">{{ customList.length }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">外部跳转跳板客户端</div>
          <div class="pf-kpi-value text-blue-600">{{ clients.length }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">出网代理状态</div>
          <div class="mt-1">
            <pf-badge :tone="hasProxy ? 'ok' : 'default'">
              {{ hasProxy ? "PF_OUTBOUND_PROXY" : "直连模式" }}
            </pf-badge>
          </div>
        </div>
      </div>

      <!-- Tabs -->
      <div class="pf-tabs" role="tablist">
        <button type="button" class="pf-tab" :class="{ 'is-active': tab === 'presets' }" @click="tab = 'presets'">
          1. 主流预设渠道 ({{ enabledBuiltinCount }}/{{ builtinList.length }})
        </button>
        <button type="button" class="pf-tab" :class="{ 'is-active': tab === 'custom' }" @click="tab = 'custom'">
          2. 自定义 OAuth2 / OIDC ({{ customList.length }})
        </button>
        <button type="button" class="pf-tab" :class="{ 'is-active': tab === 'clients' }" @click="tab = 'clients'">
          3. 第三方 URL 重定向跳板 ({{ clients.length }})
        </button>
        <button type="button" class="pf-tab" :class="{ 'is-active': tab === 'web3' }" @click="tab = 'web3'">
          4. 🦊 Web3 钱包登录
        </button>
        <button type="button" class="pf-tab" :class="{ 'is-active': tab === 'guide' }" @click="tab = 'guide'">
          5. 验签解密代码
        </button>
      </div>

      <!-- Tab 1: Built-in Presets (Compact Sub-Tabs — no long scroll) -->
      <div v-if="tab === 'presets'" class="flex flex-col gap-4">
        <div class="pf-subtabs" role="tablist">
          <button
            v-for="p in builtinList"
            :key="p.id"
            type="button"
            class="pf-subtab"
            :class="{ 'is-active': activePreset && activePreset.id === p.id }"
            @click="activePresetId = p.id"
          >
            <span
              :style="{
                width: '20px',
                height: '20px',
                borderRadius: '6px',
                display: 'inline-flex',
                alignItems: 'center',
                justifyContent: 'center',
                fontSize: '11px',
                fontWeight: '800',
                background: getPresetMeta(p.id).bg,
                color: getPresetMeta(p.id).fg,
                border: p.id === 'google' ? '1px solid rgba(148,163,184,0.4)' : 'none',
              }"
            >{{ getPresetMeta(p.id).badge }}</span>
            <span>{{ p.displayName }}</span>
            <span
              v-if="p.enabled && p.hasSecret"
              title="已启用"
              style="width:7px;height:7px;border-radius:50%;background:#10b981;display:inline-block"
            ></span>
          </button>
        </div>

        <div v-if="activePreset" :key="activePreset.id" class="pf-card flex flex-col gap-3">
          <div class="flex items-center justify-between flex-wrap gap-2">
            <div class="flex items-center gap-2">
              <span
                :style="{
                  width: '26px',
                  height: '26px',
                  borderRadius: '7px',
                  display: 'inline-flex',
                  alignItems: 'center',
                  justifyContent: 'center',
                  fontSize: '12px',
                  fontWeight: '800',
                  background: getPresetMeta(activePreset.id).bg,
                  color: getPresetMeta(activePreset.id).fg,
                  border: activePreset.id === 'google' ? '1px solid rgba(148,163,184,0.4)' : 'none',
                }"
              >{{ getPresetMeta(activePreset.id).badge }}</span>
              <strong class="text-[16px]">{{ activePreset.displayName }}</strong>
              <pf-badge tone="info">{{ activePreset.id }}</pf-badge>
              <pf-badge :tone="activePreset.enabled && activePreset.hasSecret ? 'ok' : 'default'">
                {{ activePreset.enabled && activePreset.hasSecret ? "已启用" : "未启用" }}
              </pf-badge>
            </div>
            <label class="flex items-center gap-1 text-[13px] cursor-pointer">
              <input v-model="activePreset.enabled" type="checkbox" />
              <span>启用渠道</span>
            </label>
          </div>

          <div v-if="getPresetMeta(activePreset.id).hint" class="text-[12px] pf-muted">
            开放平台入口：{{ getPresetMeta(activePreset.id).hint }}
          </div>

          <div class="text-[12px] pf-muted flex items-center justify-between gap-2 bg-slate-500/10 p-2 rounded">
            <span class="truncate">回调地址：<code>{{ activePreset.callbackUrl }}</code></span>
            <pf-button size="sm" variant="default" @click="copyText(activePreset.callbackUrl)">
              复制回调
            </pf-button>
          </div>

          <div class="pf-form">
            <div class="grid grid-cols-1 md:grid-cols-2 gap-3">
              <div class="pf-field">
                <label>Client ID / AppID</label>
                <input v-model="activePreset.clientId" placeholder="填写开放平台 Client ID 或 AppID" />
              </div>
              <div class="pf-field">
                <label>
                  Client Secret / AppSecret
                  <span v-if="activePreset.hasSecret" class="pf-muted text-[12px]">
                    （已加密保存，留空保持不变）
                  </span>
                </label>
                <input
                  v-model="activePreset.clientSecret"
                  type="password"
                  :placeholder="activePreset.hasSecret ? '••••••••••••（留空保持不变）' : '填写密钥，将以 AES-256-GCM 加密落库'"
                />
              </div>
            </div>
            <div class="grid grid-cols-1 md:grid-cols-2 gap-3">
              <div class="pf-field">
                <label>Scopes</label>
                <input v-model="activePreset.scopes" />
              </div>
              <div class="pf-field">
                <label>出网策略</label>
                <select v-model="activePreset.useProxy">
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
                :loading="savingId === activePreset.id || undefined"
                @click="savePreset(activePreset)"
              >
                保存 {{ activePreset.displayName }} 配置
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
              <label>OIDC Issuer URL</label>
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
                <label>Token 鉴权方式</label>
                <select v-model="customForm.authStyle">
                  <option value="post">Body 参数 (client_secret_post)</option>
                  <option value="basic">HTTP Basic Auth</option>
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
          <div class="pf-table-scroll">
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
                <td><code class="text-[12px]">{{ c.callbackUrl }}</code></td>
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
      </div>

      <!-- Tab 3: External Redirect Clients (Universal OAuth Broker) -->
      <div v-else-if="tab === 'clients'" class="flex flex-col gap-4">
        <div class="pf-card">
          <div class="flex items-center justify-between mb-2">
            <h2 class="m-0 text-[16px] font-semibold">
              {{ clientForm.editingExisting ? `编辑外部跳转客户端：${clientForm.clientId}` : "新增第三方 URL 重定向客户端（站群 / 异构外部系统共享登录跳板）" }}
            </h2>
            <pf-button v-if="clientForm.editingExisting" size="sm" @click="resetClientForm">
              取消编辑
            </pf-button>
          </div>
          <p class="pf-muted text-[13px] mt-0 mb-3">
            让任意外部域名或独立站点共用本中心备案好的微信 / Google / Discord 等登录通道：OAuth
            认证完成后校验白名单域名，以
            <strong>HMAC-SHA256 防篡改签名 + AES-256-GCM 密文载荷</strong> 安全重定向回第三方 URL。
          </p>

          <form class="pf-form" @submit.prevent="saveClient">
            <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
              <div class="pf-field">
                <label>客户端标识 (<code>client_id</code>)</label>
                <input
                  v-model="clientForm.clientId"
                  :disabled="clientForm.editingExisting"
                  placeholder="如 shop-uk / game-portal"
                />
              </div>
              <div class="pf-field">
                <label>应用名称</label>
                <input v-model="clientForm.name" placeholder="如 英国独立站 / 游戏社区子站" />
              </div>
              <div class="pf-field">
                <label>共享签名密钥（留空自动生成 256-bit 密钥）</label>
                <input
                  v-model="clientForm.signingSecret"
                  type="password"
                  :placeholder="clientForm.editingExisting ? '留空保持当前密钥不变' : '留空将自动生成高强度随机密钥'"
                />
              </div>
            </div>

            <div class="pf-field">
              <label>
                允许跳转的第三方回调 URL 白名单（每行或逗号分隔，支持泛子域如
                <code>https://*.example.com/sso/callback</code>）
              </label>
              <textarea
                v-model="clientForm.allowedRedirects"
                rows="3"
                placeholder="https://shop.example.com/auth/callback&#10;https://*.game-site.io/sso/callback&#10;http://localhost:3000/auth/callback"
              ></textarea>
            </div>

            <div class="grid grid-cols-1 md:grid-cols-2 gap-3">
              <div class="pf-field">
                <label>允许使用的登录渠道（逗号分隔如 <code>google,discord,wechat</code>，留空表示全部已启用渠道）</label>
                <input v-model="clientForm.allowedProviders" placeholder="留空默认允许全部已启用渠道" />
              </div>
              <div class="pf-field">
                <label>回传投递模式</label>
                <select v-model="clientForm.deliveryMode">
                  <option value="payload">
                    URL 携带签名载荷 (pf_payload + pf_sig，第三方本地零网络回源直接验签解密)
                  </option>
                  <option value="ticket">
                    短票据服务端核验 (URL 仅带 pf_ticket，第三方后端调 /api/oauth/external/verify 一次性拉取)
                  </option>
                </select>
              </div>
            </div>

            <div class="pf-toolbar flex-wrap gap-4">
              <label class="flex items-center gap-1 text-[13px] cursor-pointer">
                <input v-model="clientForm.enabled" type="checkbox" />
                <span>启用客户端</span>
              </label>
              <label class="flex items-center gap-1 text-[13px] cursor-pointer">
                <input v-model="clientForm.encryptPayload" type="checkbox" />
                <span>开启 AES-256-GCM 载荷加密（推荐：地址栏不暴露邮箱与 OpenID）</span>
              </label>
              <label class="flex items-center gap-1 text-[13px] cursor-pointer">
                <input v-model="clientForm.issuePlatformUser" type="checkbox" />
                <span>同时在本平台 auth 绑定/创建用户（纯借道跳板请勿勾选）</span>
              </label>
              <pf-button variant="primary" @click="saveClient">保存外部客户端</pf-button>
            </div>
          </form>
        </div>

        <div class="pf-card">
          <h3 class="m-0 mb-3 text-[15px] font-semibold">已授权的第三方重定向客户端</h3>
          <div class="pf-table-scroll">
          <table class="pf-table">
            <thead>
              <tr>
                <th>client_id</th>
                <th>名称</th>
                <th>允许跳转白名单</th>
                <th>安全模式</th>
                <th>状态</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="cl in clients" :key="cl.clientId">
                <td><code>{{ cl.clientId }}</code></td>
                <td>{{ cl.name }}</td>
                <td>
                  <code class="text-[12px] whitespace-pre-wrap">{{ cl.allowedRedirects }}</code>
                </td>
                <td>
                  <pf-badge tone="info">
                    {{ cl.deliveryMode === "ticket" ? "Ticket 回源核验" : cl.encryptPayload ? "HMAC + AES-GCM" : "HMAC 签名" }}
                  </pf-badge>
                  <pf-badge v-if="cl.issuePlatformUser" tone="warn" class="ml-1">同步主站账号</pf-badge>
                </td>
                <td>
                  <pf-badge :tone="cl.enabled ? 'ok' : 'default'">
                    {{ cl.enabled ? "启用" : "停用" }}
                  </pf-badge>
                </td>
                <td class="flex gap-2 flex-wrap">
                  <pf-button
                    size="sm"
                    @click="
                      copyText(
                        `${selfUrl}/api/oauth/discord/authorize?client_id=${cl.clientId}&redirect_uri=${encodeURIComponent((cl.allowedRedirects || '').split(/[\r\n,;]+/)[0] || '')}`
                      )
                    "
                  >
                    复制调用示例
                  </pf-button>
                  <pf-button size="sm" @click="editClient(cl)">编辑</pf-button>
                  <pf-button size="sm" @click="rotateClientSecret(cl.clientId)">轮换密钥</pf-button>
                  <pf-button size="sm" variant="danger" @click="removeClient(cl.clientId)">删除</pf-button>
                </td>
              </tr>
              <tr v-if="!clients.length">
                <td colspan="6"><span class="pf-muted">暂未创建外部重定向客户端（默认仅允许跳转系统内相对路径）</span></td>
              </tr>
            </tbody>
          </table>
          </div>
        </div>
      </div>

      <!-- Tab 4: Web3 Non-Custodial Wallet Login (EVM SIWE & Solana SIWS) -->
      <div v-else-if="tab === 'web3'" class="flex flex-col gap-4">
        <div class="pf-card">
          <h2 class="m-0 mb-2 text-[16px] font-semibold">
            🦊 非托管 Web3 钱包免密登录与账号绑定（EIP-4361 SIWE &amp; Solana SIWS）
          </h2>
          <p class="pf-muted text-[13px] mt-0 mb-3">
            <strong>100% 非托管安全</strong>：私钥永不离开用户浏览器钱包插件，零 Gas 消耗。后端内置纯 Go
            <code>secp256k1 ecrecover</code>（兼容 MetaMask / OKX / Rabby / WalletConnect）与
            <code>Ed25519</code>（兼容 Phantom / Backpack），既可直接登录本平台签发同源 SSO 会话，也支持通过
            <code>clientId + redirectUri</code> 为外部独立 DApp 提供加密重定向认证跳板！
          </p>

          <div class="flex flex-wrap gap-2 mb-3">
            <pf-button variant="primary" :loading="web3Busy || undefined" @click="connectAndVerifyEVM(false)">
              🦊 连接 EVM 钱包登录 (MetaMask / OKX)
            </pf-button>
            <pf-button variant="default" :loading="web3Busy || undefined" @click="connectAndVerifyEVM(true)">
              🔗 将 EVM 钱包绑定到当前账号
            </pf-button>
            <pf-button variant="primary" :loading="web3Busy || undefined" @click="connectAndVerifySolana(false)">
              👻 连接 Solana 钱包登录 (Phantom)
            </pf-button>
            <pf-button variant="default" :loading="web3Busy || undefined" @click="connectAndVerifySolana(true)">
              🔗 将 Solana 钱包绑定到当前账号
            </pf-button>
          </div>

          <div v-if="web3Result" class="mt-2">
            <div class="text-[12px] font-semibold mb-1">验签返回载荷：</div>
            <pre class="p-3 rounded bg-slate-900 text-emerald-300 text-[12px] overflow-x-auto">{{
              web3Result
            }}</pre>
          </div>
        </div>

        <div class="pf-card">
          <h3 class="m-0 mb-2 text-[15px] font-semibold">前端 DApp / 登录页极简接入示例（零第三方 Web3 库依赖）</h3>
          <pre class="p-3 rounded bg-slate-900 text-slate-100 text-[12.5px] overflow-x-auto">// 1. 请求用户 EVM 钱包地址并拉取防重放 SIWE 挑战消息（若为外部 DApp 跳板，附加 clientId 与白名单 redirectUri）
const [address] = await window.ethereum.request({ method: "eth_requestAccounts" });
const chainId = parseInt(await window.ethereum.request({ method: "eth_chainId" }), 16);
const ch = await fetch("/api/oauth/web3/challenge", {
  method: "POST",
  headers: { "Content-Type": "application/json" },
  body: JSON.stringify({ chainType: "evm", address, chainId /*, clientId: "my-dapp", redirectUri: "https://dapp.io/cb" */ }),
}).then((r) => r.json());

// 2. 唤起钱包对 EIP-4361 标准文本签名（零 Gas，私钥永不出钱包）
const signature = await window.ethereum.request({ method: "personal_sign", params: [ch.message, address] });

// 3. 提交签名换取平台 JWT（或获取第三方 DApp 加密签名回调 redirectUrl）
const res = await fetch("/api/oauth/web3/verify", {
  method: "POST",
  headers: { "Content-Type": "application/json" },
  body: JSON.stringify({ nonce: ch.nonce, message: ch.message, signature }),
}).then((r) => r.json());
if (res.mode === "external_redirect") location.href = res.redirectUrl;</pre>
        </div>
      </div>

      <!-- Tab 5: Integration Code Snippets -->
      <div v-else class="flex flex-col gap-4">
        <div class="pf-card">
          <h2 class="m-0 mb-2 text-[16px] font-semibold">场景 A：系统内应用默认跳转接入</h2>
          <pre class="p-3 rounded bg-slate-900 text-slate-100 text-[12.5px] overflow-x-auto">// 1. 拉取已启用渠道并在系统内发起跳转（默认模式无需 client_id，仅允许站内单斜杠路径）
const { providers } = await fetch("/api/oauth/providers").then((r) => r.json());
window.location.href = `/api/oauth/${providers[0].id}/authorize?return_to=/oauth-callback`;

// 2. 回调页用 oauth_code 换平台标准 JWT
const code = new URLSearchParams(location.search).get("oauth_code");
const tokens = await fetch("/api/oauth/exchange", {
  method: "POST",
  headers: { "Content-Type": "application/json" },
  body: JSON.stringify({ code }),
}).then((r) => r.json());</pre>
        </div>

        <div class="pf-card">
          <div class="flex items-center justify-between mb-3 flex-wrap gap-2">
            <h2 class="m-0 text-[16px] font-semibold">
              场景 B：第三方外部 URL 重定向（HMAC-SHA256 验签 + AES-256-GCM 解密）
            </h2>
            <div class="flex gap-2">
              <pf-button
                size="sm"
                :variant="sdkLang === 'node' ? 'primary' : 'default'"
                @click="sdkLang = 'node'"
              >
                Node.js / TS
              </pf-button>
              <pf-button
                size="sm"
                :variant="sdkLang === 'go' ? 'primary' : 'default'"
                @click="sdkLang = 'go'"
              >
                Go
              </pf-button>
              <pf-button
                size="sm"
                :variant="sdkLang === 'python' ? 'primary' : 'default'"
                @click="sdkLang = 'python'"
              >
                Python
              </pf-button>
              <pf-button
                size="sm"
                :variant="sdkLang === 'php' ? 'primary' : 'default'"
                @click="sdkLang = 'php'"
              >
                PHP
              </pf-button>
            </div>
          </div>

          <p class="pf-muted text-[13px] mt-0 mb-2">
            发起授权地址：<code>{{ selfUrl }}/api/oauth/&lt;provider&gt;/authorize?client_id=&lt;clientId&gt;&amp;redirect_uri=https://your-site.com/sso/callback&amp;ext_state=xyz</code>
          </p>

          <pre v-if="sdkLang === 'node'" class="p-3 rounded bg-slate-900 text-slate-100 text-[12.5px] overflow-x-auto">import crypto from "node:crypto";

export function verifyPlatFarmOAuthRedirect(query, signingSecret) {
  const { pf_client, pf_ts, pf_nonce, pf_enc, pf_payload, pf_sig } = query;
  if (Math.abs(Date.now() / 1000 - Number(pf_ts)) > 300) throw new Error("Expired timestamp");

  const expected = crypto
    .createHmac("sha256", signingSecret)
    .update(`${pf_client}.${pf_ts}.${pf_nonce}.${pf_enc}.${pf_payload}`)
    .digest("hex");
  if (!crypto.timingSafeEqual(Buffer.from(pf_sig, "hex"), Buffer.from(expected, "hex"))) {
    throw new Error("Invalid HMAC signature");
  }

  const raw = Buffer.from(pf_payload, "base64url");
  if (pf_enc === "none") return JSON.parse(raw.toString("utf8"));

  // AES-256-GCM: key = SHA256(signingSecret), raw = iv(12B) + ciphertext + authTag(16B)
  const key = crypto.createHash("sha256").update(signingSecret).digest();
  const decipher = crypto.createDecipheriv("aes-256-gcm", key, raw.subarray(0, 12));
  decipher.setAuthTag(raw.subarray(raw.length - 16));
  const plain = Buffer.concat([decipher.update(raw.subarray(12, raw.length - 16)), decipher.final()]);
  return JSON.parse(plain.toString("utf8")); // { provider, subject, displayName, email, state, iat, exp }
}</pre>

          <pre v-else-if="sdkLang === 'go'" class="p-3 rounded bg-slate-900 text-slate-100 text-[12.5px] overflow-x-auto">// Go 标准库零第三方依赖验签 + AES-256-GCM 解密
func VerifyPlatFarmOAuth(q url.Values, secret string) (map[string]any, error) {
	client, ts, nonce := q.Get("pf_client"), q.Get("pf_ts"), q.Get("pf_nonce")
	encMode, payload, sig := q.Get("pf_enc"), q.Get("pf_payload"), q.Get("pf_sig")
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(client + "." + ts + "." + nonce + "." + encMode + "." + payload))
	if !hmac.Equal([]byte(sig), []byte(hex.EncodeToString(mac.Sum(nil)))) {
		return nil, errors.New("invalid hmac")
	}
	raw, _ := base64.RawURLEncoding.DecodeString(payload)
	if encMode == "aes-256-gcm" {
		key := sha256.Sum256([]byte(secret))
		block, _ := aes.NewCipher(key[:])
		gcm, _ := cipher.NewGCM(block)
		raw, _ = gcm.Open(nil, raw[:12], raw[12:], nil)
	}
	var user map[string]any
	return user, json.Unmarshal(raw, &user)
}</pre>

          <pre v-else-if="sdkLang === 'python'" class="p-3 rounded bg-slate-900 text-slate-100 text-[12.5px] overflow-x-auto">import base64, hashlib, hmac, json, time
from cryptography.hazmat.primitives.ciphers.aead import AESGCM

def verify_platfarm_oauth(params: dict, secret: str) -> dict:
    ts = int(params["pf_ts"])
    assert abs(time.time() - ts) <= 300, "expired"
    msg = f"{params['pf_client']}.{params['pf_ts']}.{params['pf_nonce']}.{params['pf_enc']}.{params['pf_payload']}".encode()
    expected = hmac.new(secret.encode(), msg, hashlib.sha256).hexdigest()
    assert hmac.compare_digest(params["pf_sig"], expected), "bad signature"
    pad = "=" * (-len(params["pf_payload"]) % 4)
    raw = base64.urlsafe_b64decode(params["pf_payload"] + pad)
    if params["pf_enc"] == "aes-256-gcm":
        key = hashlib.sha256(secret.encode()).digest()
        raw = AESGCM(key).decrypt(raw[:12], raw[12:], None)
    return json.loads(raw)</pre>

          <pre v-else class="p-3 rounded bg-slate-900 text-slate-100 text-[12.5px] overflow-x-auto">&lt;?php
function verifyPlatFarmOAuth(array $q, string $secret): array {
    if (abs(time() - (int)$q['pf_ts']) > 300) throw new Exception('Expired');
    $msg = "{$q['pf_client']}.{$q['pf_ts']}.{$q['pf_nonce']}.{$q['pf_enc']}.{$q['pf_payload']}";
    if (!hash_equals(hash_hmac('sha256', $msg, $secret), $q['pf_sig'])) {
        throw new Exception('Invalid HMAC');
    }
    $raw = base64_decode(strtr($q['pf_payload'], '-_', '+/'));
    if ($q['pf_enc'] === 'aes-256-gcm') {
        $key = hash('sha256', $secret, true);
        $iv  = substr($raw, 0, 12);
        $tag = substr($raw, -16);
        $ct  = substr($raw, 12, -16);
        $raw = openssl_decrypt($ct, 'aes-256-gcm', $key, OPENSSL_RAW_DATA, $iv, $tag);
    }
    return json_decode($raw, true);
}</pre>
        </div>
      </div>
    </div>
  </div>
</template>
