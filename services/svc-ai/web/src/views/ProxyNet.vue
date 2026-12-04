<script setup>
import { ref } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  proxyOverview: {
    type: Object,
    default: () => ({ configured: false, reachable: false }),
  },
});

const probing = ref(false);
const probeResults = ref([]);
const customTarget = ref("");
const errMsg = ref("");

function refresh() {
  router.reload({ only: ["proxyOverview"] });
}

async function runProbe() {
  errMsg.value = "";
  probing.value = true;
  try {
    const targets = customTarget.value.trim()
      ? [
          "https://api.openai.com/v1/models",
          "https://api.anthropic.com",
          "https://api.deepseek.com",
          customTarget.value.trim(),
        ]
      : [];
    const resp = await fetch("/api/ai/admin/proxy/probe", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      credentials: "same-origin",
      body: JSON.stringify(targets.length ? { targets } : {}),
    });
    const data = await resp.json();
    if (!resp.ok) {
      errMsg.value = data.error || "探测失败";
      return;
    }
    probeResults.value = data.results || [];
  } catch (e) {
    errMsg.value = String(e.message || e);
  } finally {
    probing.value = false;
  }
}
</script>

<template>
  <div class="flex flex-col gap-4">
    <pf-alert v-if="errMsg" tone="danger">{{ errMsg }}</pf-alert>

    <!-- 基础设施代理状态总览 -->
    <div class="pf-card flex items-center justify-between flex-wrap gap-4">
      <div>
        <div class="flex items-center gap-2">
          <span class="font-semibold text-[16px]">平台统一出网代理 (PF_OUTBOUND_PROXY)</span>
          <pf-badge v-if="!proxyOverview?.configured">直连模式 (未启用代理)</pf-badge>
          <pf-badge v-else-if="proxyOverview?.reachable" tone="ok">
            🟢 连通正常 ({{ proxyOverview.tcpLatencyMs }} ms)
          </pf-badge>
          <pf-badge v-else tone="danger">🔴 代理不可达</pf-badge>
        </div>
        <div class="mt-2 text-[13px] pf-muted space-y-1">
          <div v-if="proxyOverview?.configured">
            代理地址: <span class="pf-code">{{ proxyOverview.proxyUrl }}</span>
          </div>
          <div v-if="proxyOverview?.mihomoGroup">
            Mihomo 激活策略组: <span class="pf-code">{{ proxyOverview.mihomoGroup.name }}</span> →
            <pf-badge tone="info">{{ proxyOverview.mihomoGroup.now }}</pf-badge>
          </div>
          <div v-if="proxyOverview?.reason">{{ proxyOverview.reason }}</div>
        </div>
      </div>
      <div class="pf-toolbar gap-2">
        <pf-button variant="default" size="sm" @click="refresh">刷新状态</pf-button>
        <pf-button variant="primary" size="sm" :loading="probing || undefined" @click="runProbe">
          ⚡ 一键探测国内外大模型连通性
        </pf-button>
      </div>
    </div>

    <!-- 连通性实测面板 -->
    <div class="pf-card">
      <div class="flex items-center justify-between flex-wrap gap-2 mb-3">
        <h3 class="m-0 text-[15px] font-semibold">出网分流实测（验证国内直连 × 海外走代理）</h3>
        <div class="flex items-center gap-2">
          <input
            v-model="customTarget"
            class="px-2.5 py-1 text-[13px] rounded border border-[var(--pf-border)] bg-[var(--pf-surface)] w-64"
            placeholder="附加探测 URL（如 https://api.x.ai）"
          />
          <pf-button size="sm" variant="default" :loading="probing || undefined" @click="runProbe">
            开始探测
          </pf-button>
        </div>
      </div>

      <table v-if="probeResults.length" class="pf-table">
        <thead>
          <tr>
            <th>目标端点</th>
            <th>实际选路通道</th>
            <th>状态</th>
            <th>HTTP 响应码</th>
            <th>端到端耗时</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="r in probeResults" :key="r.target">
            <td class="ai-mono">{{ r.target }}</td>
            <td><pf-badge tone="info">{{ r.via }}</pf-badge></td>
            <td>
              <pf-badge :tone="r.reachable ? 'ok' : 'danger'">
                {{ r.reachable ? "可达" : "失败" }}
              </pf-badge>
            </td>
            <td>{{ r.status || "—" }}</td>
            <td class="pf-muted">{{ r.latencyMs }} ms <span v-if="r.error" class="text-red-600">({{ r.error }})</span></td>
          </tr>
        </tbody>
      </table>
      <p v-else class="pf-muted text-[13px] m-0">
        点击右上角「一键探测」，将并发验证海外模型（OpenAI / Anthropic）经代理出口与国内模型（DeepSeek）直连通道的实际延迟。
      </p>
    </div>

    <!-- 三种接入模式速查 -->
    <div class="pf-card text-[13px] space-y-2">
      <div class="font-semibold text-[14px]">基础设施代理三种标准接入方式</div>
      <div>
        <strong>模式 A（内置 Mihomo/Clash 容器）：</strong>复制 <span class="pf-code">deploy/proxy/config.example.yaml</span> 为 <span class="pf-code">deploy/proxy/config.yaml</span>，在 <span class="pf-code">.env</span> 设 <span class="pf-code">PF_OUTBOUND_PROXY=http://outbound-proxy:7897</span>，启动时加 <span class="pf-code">--profile proxy</span>。
      </div>
      <div>
        <strong>模式 B（复用宿主机或同机已有 Clash，如 magpie-clash）：</strong>无需开启 <span class="pf-code">--profile proxy</span>，直接设 <span class="pf-code">PF_OUTBOUND_PROXY=http://host.docker.internal:7897</span>（或叠加 <span class="pf-code">-f deploy/compose.external-proxy.yml</span>）。
      </div>
      <div>
        <strong>模式 C（多机集群共享出口网关）：</strong>在独立出口机运行代理，所有业务节点统一配置 <span class="pf-code">PF_OUTBOUND_PROXY=http://10.0.0.254:7897</span>；平台 <span class="pf-code">pctl sync</span> 会自动把全平台所有内网服务写入 <span class="pf-code">NO_PROXY</span> 并保护第三方插件 Squid 域名白名单。
      </div>
    </div>
  </div>
</template>
