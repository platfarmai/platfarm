<script setup>
import { ref, computed, onMounted, onBeforeUnmount, nextTick } from "vue";
import { router } from "@inertiajs/vue3";
import { Terminal } from "@xterm/xterm";
import { FitAddon } from "@xterm/addon-fit";
import "@xterm/xterm/css/xterm.css";
import { formatAbs, confirmDanger } from "../utils.js";

const props = defineProps({
  overview: {
    type: Object,
    default: () => ({ workerOnline: false, runners: [], tasks: [] }),
  },
});

const adminBase = "/api/ai/admin/cli";
const localErr = ref("");
const localMsg = ref("");

// 安装日志抽屉与轮询
const activeLogRunner = ref("");
const installLogText = ref("");
const installRunning = ref(false);
let logTimer = null;

// Web Console (xterm.js + WebSocket PTY)
const showTerminal = ref(false);
const termPreset = ref("shell");
const termConnected = ref(false);
const termContainer = ref(null);
const extractedURLs = ref([]);
const extractedCodes = ref([]);
const pasteInput = ref("");

let term = null;
let fitAddon = null;
let ws = null;
let resizeObserver = null;

// 在线试跑表单
const showTaskForm = ref(false);
const submittingTask = ref(false);
const selectedTaskDetail = ref(null);
const taskForm = ref({
  runner: "claude",
  model: "",
  prompt: "",
});

const runners = computed(() => props.overview?.runners || []);
const tasks = computed(() => props.overview?.tasks || []);
const workerOnline = computed(() => !!props.overview?.workerOnline);

function refreshOverview() {
  router.reload({ only: ["cliOverview"] });
}

async function triggerInstall(r, action) {
  localErr.value = "";
  localMsg.value = "";
  if (action === "uninstall") {
    const ok = await confirmDanger(`确认卸载 ${r.title} 可执行文件？（订阅登录凭证目录将保留，重装无需再登录）`);
    if (!ok) return;
  }
  try {
    const resp = await fetch(`${adminBase}/runners/${encodeURIComponent(r.id)}/install`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({ action }),
    });
    const data = await resp.json();
    if (!resp.ok) {
      localErr.value = data.error || "操作失败";
      return;
    }
    openInstallLogs(r.id);
    refreshOverview();
  } catch (e) {
    localErr.value = String(e.message || e);
  }
}

function openInstallLogs(runnerId) {
  activeLogRunner.value = runnerId;
  pollInstallLogs();
  if (logTimer) clearInterval(logTimer);
  logTimer = setInterval(pollInstallLogs, 1200);
}

async function pollInstallLogs() {
  if (!activeLogRunner.value) return;
  try {
    const resp = await fetch(`${adminBase}/runners/${encodeURIComponent(activeLogRunner.value)}/logs`, {
      credentials: "same-origin",
    });
    if (!resp.ok) return;
    const data = await resp.json();
    installLogText.value = data.logs || "";
    installRunning.value = !!data.running;
    if (!data.running && logTimer) {
      clearInterval(logTimer);
      logTimer = null;
      refreshOverview();
    }
  } catch {
    // ignore transient poll error
  }
}

function closeInstallLogs() {
  activeLogRunner.value = "";
  if (logTimer) {
    clearInterval(logTimer);
    logTimer = null;
  }
}

// 从 PTY ANSI 输出中智能提取 OAuth 授权 URL 与设备码 (如 XXXX-XXXX)
function inspectTerminalOutput(chunk) {
  // eslint-disable-next-line no-control-regex
  const clean = String(chunk || "").replace(/\x1B\[[0-?]*[ -/]*[@-~]/g, "");
  const urlMatches = clean.match(/https:\/\/[^\s"'<>)\]]+/g) || [];
  for (const rawUrl of urlMatches) {
    const trimmed = rawUrl.replace(/[.,;]+$/, "");
    if (trimmed.length > 16 && !extractedURLs.value.includes(trimmed)) {
      extractedURLs.value = [trimmed, ...extractedURLs.value].slice(0, 4);
    }
  }
  const codeMatches = clean.match(/\b[A-Z0-9]{4}-[A-Z0-9]{4}\b/g) || [];
  for (const code of codeMatches) {
    if (!extractedCodes.value.includes(code)) {
      extractedCodes.value = [code, ...extractedCodes.value].slice(0, 3);
    }
  }
}

async function openTerminal(preset = "shell") {
  localErr.value = "";
  termPreset.value = preset;
  extractedURLs.value = [];
  extractedCodes.value = [];
  showTerminal.value = true;
  await nextTick();

  disconnectWsOnly();
  if (!term && termContainer.value) {
    term = new Terminal({
      cursorBlink: true,
      fontSize: 13,
      fontFamily: 'ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, "Liberation Mono", monospace',
      theme: {
        background: "#0f172a",
        foreground: "#e2e8f0",
        cursor: "#38bdf8",
      },
      rows: 24,
      cols: 100,
    });
    fitAddon = new FitAddon();
    term.loadAddon(fitAddon);
    term.open(termContainer.value);
    fitAddon.fit();

    term.onData((data) => {
      if (ws && ws.readyState === WebSocket.OPEN) {
        ws.send(JSON.stringify({ type: "input", data }));
      }
    });

    resizeObserver = new ResizeObserver(() => {
      if (fitAddon && term) {
        fitAddon.fit();
        if (ws && ws.readyState === WebSocket.OPEN) {
          ws.send(JSON.stringify({ type: "resize", cols: term.cols, rows: term.rows }));
        }
      }
    });
    resizeObserver.observe(termContainer.value);
  } else if (term) {
    term.clear();
    fitAddon?.fit();
  }

  // 1. 申请 60 秒一次性 WebSocket Ticket
  let ticket = "";
  try {
    const resp = await fetch(`${adminBase}/terminal-ticket`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({ preset }),
    });
    const data = await resp.json();
    if (!resp.ok || !data.ticket) {
      term?.writeln(`\x1b[31m获取终端票据失败: ${data.error || resp.status}\x1b[0m`);
      return;
    }
    ticket = data.ticket;
  } catch (e) {
    term?.writeln(`\x1b[31m请求失败: ${e.message || e}\x1b[0m`);
    return;
  }

  // 2. 建立同源 WebSocket 连接（Kong 自动升级并验证 Cookie）
  const proto = window.location.protocol === "https:" ? "wss:" : "ws:";
  const cols = term?.cols || 100;
  const rows = term?.rows || 24;
  const wsUrl = `${proto}//${window.location.host}${adminBase}/terminal/ws?ticket=${encodeURIComponent(ticket)}&cols=${cols}&rows=${rows}`;

  ws = new WebSocket(wsUrl);
  ws.onopen = () => {
    termConnected.value = true;
    term?.focus();
  };
  ws.onmessage = (ev) => {
    try {
      const msg = JSON.parse(ev.data);
      if (msg.type === "output" && msg.data) {
        term?.write(msg.data);
        inspectTerminalOutput(msg.data);
      } else if (msg.type === "error" && msg.data) {
        term?.writeln(`\r\n\x1b[31m${msg.data}\x1b[0m`);
      } else if (msg.type === "exit") {
        term?.writeln("\r\n\x1b[33m[会话已结束，正在自动刷新 CLI 登录就绪状态...]\x1b[0m");
        termConnected.value = false;
        setTimeout(refreshOverview, 600);
      }
    } catch {
      term?.write(String(ev.data));
    }
  };
  ws.onclose = () => {
    termConnected.value = false;
    refreshOverview();
  };
  ws.onerror = () => {
    term?.writeln("\r\n\x1b[31m[WebSocket 终端连接断开]\x1b[0m");
    termConnected.value = false;
  };
}

function disconnectWsOnly() {
  if (ws) {
    try {
      ws.close();
    } catch {
      // ignore
    }
    ws = null;
  }
  termConnected.value = false;
}

function closeTerminalPanel() {
  disconnectWsOnly();
  showTerminal.value = false;
  refreshOverview();
}

function sendPasteLine() {
  if (!pasteInput.value) return;
  if (ws && ws.readyState === WebSocket.OPEN) {
    ws.send(JSON.stringify({ type: "input", data: pasteInput.value + "\r" }));
    pasteInput.value = "";
    term?.focus();
  }
}

async function copyText(txt) {
  try {
    await navigator.clipboard.writeText(txt);
    localMsg.value = `已复制: ${txt}`;
    setTimeout(() => {
      localMsg.value = "";
    }, 2500);
  } catch {
    // ignore
  }
}

async function submitTestTask() {
  localErr.value = "";
  if (!taskForm.value.prompt.trim()) {
    localErr.value = "请填写任务提示词";
    return;
  }
  submittingTask.value = true;
  try {
    const resp = await fetch("/api/ai/v1/cli/tasks", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify({
        runner: taskForm.value.runner,
        model: taskForm.value.model.trim(),
        prompt: taskForm.value.prompt.trim(),
      }),
    });
    const data = await resp.json();
    if (!resp.ok) {
      localErr.value = data.error || "提交任务失败";
      return;
    }
    localMsg.value = `任务已提交 (${data.id})，后台串行执行中`;
    taskForm.value.prompt = "";
    showTaskForm.value = false;
    refreshOverview();
  } catch (e) {
    localErr.value = String(e.message || e);
  } finally {
    submittingTask.value = false;
  }
}

onMounted(() => {
  // 若有正在安装的 runner，自动跟踪
  const running = runners.value.find((r) => r.installing);
  if (running) openInstallLogs(running.id);
});

onBeforeUnmount(() => {
  closeInstallLogs();
  disconnectWsOnly();
  resizeObserver?.disconnect();
  term?.dispose();
});
</script>

<template>
  <div class="flex flex-col gap-4">
    <pf-alert v-if="localErr" tone="danger">{{ localErr }}</pf-alert>
    <pf-alert v-if="localMsg" tone="ok">{{ localMsg }}</pf-alert>

    <!-- 顶部状态与快捷操作 -->
    <div class="pf-card flex items-center justify-between flex-wrap gap-3">
      <div>
        <div class="flex items-center gap-2">
          <span class="font-semibold text-[15px]">AI CLI 沙箱执行器 (ai-cli-worker)</span>
          <pf-badge :tone="workerOnline ? 'ok' : 'warn'">
            {{ workerOnline ? "在线运行中" : "未启动 (--profile ai-cli)" }}
          </pf-badge>
        </div>
        <p class="ai-hint mt-1">
          所有官方 CLI 与订阅登录态均挂载在独立持久化卷 <span class="pf-code">pf-ai-cli-data (/data/cli)</span>，升级或重建容器<strong>免重装、免重新登录</strong>。
        </p>
        <p v-if="!workerOnline && overview?.workerError" class="text-[13px] text-amber-600 mt-1 m-0">
          {{ overview.workerError }}
        </p>
      </div>
      <div class="pf-toolbar gap-2">
        <pf-button variant="default" size="sm" @click="refreshOverview">刷新状态</pf-button>
        <pf-button v-if="workerOnline" variant="default" size="sm" @click="openTerminal('shell')">
          💻 打开 Web Console 终端
        </pf-button>
        <pf-button v-if="workerOnline" variant="primary" size="sm" @click="showTaskForm = !showTaskForm">
          {{ showTaskForm ? "收起试跑" : "▶ 提交测试任务" }}
        </pf-button>
      </div>
    </div>

    <!-- 4 大官方 CLI 按需安装与授权卡片 -->
    <div v-if="workerOnline" class="grid grid-cols-1 md:grid-cols-2 gap-4">
      <div v-for="r in runners" :key="r.id" class="pf-card flex flex-col justify-between gap-3">
        <div>
          <div class="flex items-center justify-between gap-2">
            <div>
              <span class="font-semibold text-[16px]">{{ r.title }}</span>
              <span class="pf-muted text-[12px] ml-2">{{ r.vendor }}</span>
            </div>
            <pf-badge v-if="r.installing" tone="info">⏳ 正在 {{ r.lastInstallOp || "安装" }}...</pf-badge>
            <pf-badge v-else-if="r.ready" tone="ok">🟢 已就绪 (Ready)</pf-badge>
            <pf-badge v-else-if="r.installed" tone="warn">🟡 已安装 · 待登录</pf-badge>
            <pf-badge v-else>⚪ 未安装</pf-badge>
          </div>

          <div class="mt-2 text-[13px] pf-muted space-y-1">
            <div>安装源: <span class="pf-code">{{ r.installHint }}</span></div>
            <div v-if="r.installed">当前版本: <span class="pf-code">{{ r.version || "已安装" }}</span> · 活跃任务: {{ r.activeTasks || 0 }}</div>
            <div v-if="r.lastError" class="text-red-600">最近错误: {{ r.lastError }}</div>
          </div>
        </div>

        <div class="pf-toolbar flex-wrap gap-2 pt-2 border-t border-[var(--pf-border)]">
          <pf-button
            v-if="!r.installed"
            variant="primary"
            size="sm"
            :disabled="r.installing || undefined"
            @click="triggerInstall(r, 'install')"
          >
            一键安装
          </pf-button>
          <template v-else>
            <pf-button variant="primary" size="sm" @click="openTerminal(r.id)">
              🔑 {{ r.loggedIn ? "重新授权登录" : "Web 终端交互登录" }}
            </pf-button>
            <pf-button
              variant="default"
              size="sm"
              :disabled="r.installing || undefined"
              @click="triggerInstall(r, 'upgrade')"
            >
              检查升级
            </pf-button>
            <pf-button
              variant="danger"
              size="sm"
              :disabled="r.installing || undefined"
              @click="triggerInstall(r, 'uninstall')"
            >
              卸载
            </pf-button>
          </template>
          <pf-button variant="ghost" size="sm" @click="openInstallLogs(r.id)">查看日志</pf-button>
        </div>
      </div>
    </div>

    <!-- 实时安装日志面板 -->
    <div v-if="activeLogRunner" class="pf-card">
      <div class="flex items-center justify-between mb-2">
        <span class="font-semibold text-[14px]">
          📦 {{ activeLogRunner }} 安装/升级实时日志
          <pf-badge v-if="installRunning" tone="info" class="ml-2">运行中...</pf-badge>
        </span>
        <pf-button variant="ghost" size="sm" @click="closeInstallLogs">关闭</pf-button>
      </div>
      <pre class="cli-log-box">{{ installLogText || "等待输出..." }}</pre>
    </div>

    <!-- 内嵌 xterm.js 真 PTY 交互式 Web Console -->
    <div v-if="showTerminal" class="pf-card">
      <div class="flex items-center justify-between flex-wrap gap-2 mb-3">
        <div class="flex items-center gap-2 flex-wrap">
          <span class="font-semibold text-[15px]">🖥 Web Console 交互终端</span>
          <pf-badge :tone="termConnected ? 'ok' : 'default'">
            {{ termConnected ? `已连接 (${termPreset})` : "已断开" }}
          </pf-badge>
          <pf-button size="sm" variant="default" @click="openTerminal('claude')">🔑 登录 Claude</pf-button>
          <pf-button size="sm" variant="default" @click="openTerminal('codex')">🔑 登录 Codex</pf-button>
          <pf-button size="sm" variant="default" @click="openTerminal('agy')">🔑 登录 Agy</pf-button>
          <pf-button size="sm" variant="default" @click="openTerminal('grok')">🔑 登录 Grok</pf-button>
          <pf-button size="sm" variant="default" @click="openTerminal('shell')">💻 维护 Shell</pf-button>
        </div>
        <pf-button size="sm" variant="ghost" @click="closeTerminalPanel">关闭终端并刷新状态</pf-button>
      </div>

      <!-- 智能提取的 OAuth 链接与设备码辅助条 -->
      <div v-if="extractedURLs.length || extractedCodes.length || termConnected" class="cli-assist-bar mb-3">
        <div v-if="extractedURLs.length" class="flex items-center flex-wrap gap-2 mb-2">
          <span class="text-[12px] font-semibold">🔗 检测到授权链接：</span>
          <a
            v-for="u in extractedURLs"
            :key="u"
            :href="u"
            target="_blank"
            rel="noopener noreferrer"
            class="cli-auth-link"
          >
            打开官方授权页 ↗
          </a>
        </div>
        <div v-if="extractedCodes.length" class="flex items-center flex-wrap gap-2 mb-2">
          <span class="text-[12px] font-semibold">🔢 检测到设备码 (Device Code)：</span>
          <pf-button v-for="c in extractedCodes" :key="c" size="sm" variant="default" @click="copyText(c)">
            📋 复制 {{ c }}
          </pf-button>
        </div>
        <form v-if="termConnected" class="flex items-center gap-2" @submit.prevent="sendPasteLine">
          <input
            v-model="pasteInput"
            class="flex-1 px-2.5 py-1.5 text-[13px] rounded border border-[var(--pf-border)] bg-[var(--pf-surface)]"
            placeholder="在此粘贴 OAuth 授权回调码 / Token 或任意指令，回车直接发送至终端..."
          />
          <pf-button size="sm" variant="primary" @click="sendPasteLine">发送并回车</pf-button>
        </form>
      </div>

      <div ref="termContainer" class="cli-xterm-wrap"></div>
    </div>

    <!-- 在线任务试跑表单 -->
    <div v-if="showTaskForm" class="pf-card">
      <h3 class="m-0 mb-3 text-[15px] font-semibold">在线试跑异步 CLI 任务 (/api/ai/v1/cli/tasks)</h3>
      <form class="pf-form" @submit.prevent="submitTestTask">
        <div class="grid grid-cols-1 md:grid-cols-2 gap-3">
          <div class="pf-field">
            <label>选择执行器 (Runner)</label>
            <select v-model="taskForm.runner">
              <option value="claude">claude (Claude Code)</option>
              <option value="codex">codex (OpenAI Codex)</option>
              <option value="agy">agy (Google Antigravity)</option>
              <option value="grok">grok (xAI Grok)</option>
            </select>
          </div>
          <div class="pf-field">
            <label>指定模型（可选，留空用 CLI 默认模型）</label>
            <input v-model="taskForm.model" placeholder="如 sonnet / gpt-5 / gemini-2.5-pro" />
          </div>
        </div>
        <div class="pf-field mt-3">
          <label>任务提示词 (Prompt)</label>
          <textarea
            v-model="taskForm.prompt"
            rows="3"
            placeholder="如：请用中文总结容器化多租户架构的三条核心优势，并以 JSON 输出到 output.json"
          ></textarea>
        </div>
        <div class="pf-toolbar mt-3">
          <pf-button variant="primary" :loading="submittingTask || undefined" @click="submitTestTask">提交执行</pf-button>
          <pf-button variant="ghost" @click="showTaskForm = false">取消</pf-button>
        </div>
      </form>
    </div>

    <!-- 最近 CLI 任务列表 -->
    <div class="pf-card">
      <div class="flex items-center justify-between mb-3">
        <h3 class="m-0 text-[15px] font-semibold">最近 CLI 异步任务记录</h3>
        <span class="pf-muted text-[13px]">最近 {{ tasks.length }} 条</span>
      </div>
      <table class="pf-table">
        <thead>
          <tr>
            <th>任务 ID</th>
            <th>调用方</th>
            <th>Runner</th>
            <th>状态</th>
            <th>耗时</th>
            <th>创建时间</th>
            <th>操作</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="t in tasks" :key="t.id">
            <td class="ai-mono">{{ t.id }}</td>
            <td><span class="pf-code">{{ t.caller }}</span></td>
            <td><pf-badge>{{ t.runner }}</pf-badge></td>
            <td>
              <pf-badge :tone="t.status === 'done' ? 'ok' : t.status === 'failed' ? 'danger' : 'info'">
                {{ t.status }}
              </pf-badge>
            </td>
            <td class="pf-muted">{{ t.durationMs ? `${t.durationMs} ms` : "—" }}</td>
            <td class="pf-muted">{{ formatAbs(t.createdAt) }}</td>
            <td>
              <pf-button size="sm" variant="default" @click="selectedTaskDetail = t">查看产出</pf-button>
            </td>
          </tr>
          <tr v-if="!tasks.length">
            <td colspan="7"><span class="pf-muted">（暂无 CLI 任务记录）</span></td>
          </tr>
        </tbody>
      </table>

      <div v-if="selectedTaskDetail" class="mt-4 pt-3 border-t border-[var(--pf-border)]">
        <div class="flex items-center justify-between mb-2">
          <span class="font-semibold text-[14px]">任务详情: {{ selectedTaskDetail.id }}</span>
          <pf-button size="sm" variant="ghost" @click="selectedTaskDetail = null">收起</pf-button>
        </div>
        <p v-if="selectedTaskDetail.errorMsg" class="text-red-600 text-[13px] m-0 mb-2">
          错误: {{ selectedTaskDetail.errorMsg }}
        </p>
        <pre class="cli-log-box">{{ selectedTaskDetail.outputText || "（尚无输出内容）" }}</pre>
      </div>
    </div>
  </div>
</template>

<style scoped>
.cli-xterm-wrap {
  background: #0f172a;
  border-radius: 8px;
  padding: 10px;
  min-height: 360px;
  overflow: hidden;
}
.cli-log-box {
  background: #0f172a;
  color: #e2e8f0;
  padding: 12px;
  border-radius: 8px;
  font-size: 12px;
  max-height: 280px;
  overflow: auto;
  white-space: pre-wrap;
  word-break: break-all;
  margin: 0;
}
.cli-assist-bar {
  background: var(--pf-accent-weak);
  border: 1px solid var(--pf-border);
  border-radius: 8px;
  padding: 10px 12px;
}
.cli-auth-link {
  display: inline-block;
  padding: 3px 10px;
  border-radius: 6px;
  background: var(--pf-accent);
  color: #fff;
  font-size: 12px;
  text-decoration: none;
}
</style>
