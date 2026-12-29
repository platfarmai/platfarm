<script setup>
import { computed, ref } from "vue";
import { router } from "@inertiajs/vue3";

const props = defineProps({
  jobs: { type: Array, default: () => [] },
  schedules: { type: Array, default: () => [] },
  channels: { type: Array, default: () => [] },
  workers: { type: Array, default: () => [] },
  filters: { type: Object, default: () => ({ status: "", channel: "", tab: "" }) },
  stats: {
    type: Object,
    default: () => ({ total: 0, pending: 0, running: 0, done: 0, dead: 0, canceled: 0, schedules: 0, channels: 0, onlineWorkers: 0 }),
  },
  flash: { type: Object, default: () => ({}) },
  errors: { type: Object, default: () => ({}) },
  auth: { type: Object, default: () => ({}) },
});

const isSuperAdmin = computed(() => props.auth?.role === "admin" && Number(props.auth?.tenantId || 0) === 0);
const initialTab = props.filters?.tab === "workers" && !isSuperAdmin.value ? "jobs" : (props.filters?.tab || "jobs");
const tab = ref(initialTab);
const busyKey = ref(null);
const currentStatus = computed(() => props.filters?.status || "");
const currentChannel = computed(() => props.filters?.channel || "");

const showNewSchedule = ref(false);
const newSched = ref({
  name: "",
  cron: "*/5 * * * *",
  type: "",
  channel: "default",
  priority: 50,
  timezone: "Asia/Shanghai",
  misfirePolicy: "fire_once",
  overlapPolicy: "skip",
  maxAttempts: 5,
  timeoutSec: 15,
  backoffStrategy: "exponential",
  webhook: "",
  payload: "{}",
});

const showNewChannel = ref(false);
const newChan = ref({
  name: "",
  description: "",
  maxConcurrency: 8,
  rateLimitPerMin: 0,
  defaultTimeoutSec: 15,
  defaultMaxAttempts: 5,
  backoffStrategy: "exponential",
  baseBackoffSec: 60,
});

const runsDialogJob = ref(null);
const runsList = ref([]);
const runsLoading = ref(false);
const runsError = ref("");

function applyJobFilters(status, channel) {
  const query = {};
  if (status) query.status = status;
  if (channel) query.channel = channel;
  if (tab.value && tab.value !== "jobs") query.tab = tab.value;
  router.get("/api/jobs/console", query, { preserveState: true, replace: true });
}

function reloadAll() {
  router.reload({ only: ["jobs", "schedules", "channels", "workers", "stats", "flash"] });
}

function retryJob(job) {
  busyKey.value = `job-${job.id}`;
  router.post(
    "/api/jobs/console/retry",
    { id: job.id, status: currentStatus.value, channel: currentChannel.value },
    { preserveScroll: true, onFinish: () => (busyKey.value = null) }
  );
}

function cancelJob(job) {
  busyKey.value = `job-${job.id}`;
  router.post(
    "/api/jobs/console/cancel",
    { id: job.id, status: currentStatus.value, channel: currentChannel.value },
    { preserveScroll: true, onFinish: () => (busyKey.value = null) }
  );
}

function replayDLQ() {
  busyKey.value = "dlq";
  router.post(
    "/api/jobs/console/dlq-replay",
    { status: currentStatus.value, channel: currentChannel.value },
    { preserveScroll: true, onFinish: () => (busyKey.value = null) }
  );
}

async function openJobRuns(job) {
  runsDialogJob.value = job;
  runsList.value = [];
  runsError.value = "";
  runsLoading.value = true;
  try {
    const resp = await fetch(`/api/jobs/console/runs/${job.id}`, { credentials: "same-origin" });
    if (resp.ok) {
      const data = await resp.json();
      runsList.value = data.items || [];
    } else {
      runsError.value = `加载执行轨迹失败 (HTTP ${resp.status})`;
    }
  } catch (err) {
    runsError.value = err?.message || "加载执行轨迹失败";
  } finally {
    runsLoading.value = false;
  }
}

function createSchedule() {
  busyKey.value = "new-sched";
  router.post("/api/jobs/console/schedules/create", newSched.value, {
    preserveScroll: true,
    onSuccess: (page) => {
      if (!page?.props?.flash?.error) {
        showNewSchedule.value = false;
        newSched.value = { ...newSched.value, name: "", type: "", webhook: "" };
      }
    },
    onFinish: () => (busyKey.value = null),
  });
}

function toggleSchedule(sc) {
  busyKey.value = `sc-${sc.id}`;
  router.post(
    "/api/jobs/console/schedules/toggle",
    { id: sc.id, enabled: !sc.enabled },
    { preserveScroll: true, onFinish: () => (busyKey.value = null) }
  );
}

function triggerSchedule(sc) {
  busyKey.value = `sc-trig-${sc.id}`;
  router.post(
    "/api/jobs/console/schedules/trigger",
    { id: sc.id },
    { preserveScroll: true, onFinish: () => (busyKey.value = null) }
  );
}

function deleteSchedule(sc) {
  busyKey.value = `sc-del-${sc.id}`;
  router.post(
    "/api/jobs/console/schedules/delete",
    { id: sc.id },
    { preserveScroll: true, onFinish: () => (busyKey.value = null) }
  );
}

function saveChannel() {
  busyKey.value = "new-chan";
  router.post("/api/jobs/console/channels/save", newChan.value, {
    preserveScroll: true,
    onSuccess: (page) => {
      if (!page?.props?.flash?.error) {
        showNewChannel.value = false;
        newChan.value = {
          name: "",
          description: "",
          maxConcurrency: 8,
          rateLimitPerMin: 0,
          defaultTimeoutSec: 15,
          defaultMaxAttempts: 5,
          backoffStrategy: "exponential",
          baseBackoffSec: 60,
        };
      }
    },
    onFinish: () => (busyKey.value = null),
  });
}

function editChannel(ch) {
  newChan.value = {
    name: ch.name,
    description: ch.description || "",
    maxConcurrency: ch.maxConcurrency || 8,
    rateLimitPerMin: ch.rateLimitPerMin || 0,
    defaultTimeoutSec: ch.defaultTimeoutSec || 15,
    defaultMaxAttempts: ch.defaultMaxAttempts || 5,
    backoffStrategy: ch.backoffStrategy || "exponential",
    baseBackoffSec: ch.baseBackoffSec || 60,
  };
  showNewChannel.value = true;
}

function toggleChannel(ch) {
  busyKey.value = `ch-${ch.name}`;
  router.post(
    "/api/jobs/console/channels/toggle",
    { name: ch.name, paused: !ch.paused },
    { preserveScroll: true, onFinish: () => (busyKey.value = null) }
  );
}

function deleteChannel(ch) {
  busyKey.value = `ch-del-${ch.name}`;
  router.post(
    "/api/jobs/console/channels/delete",
    { name: ch.name },
    { preserveScroll: true, onFinish: () => (busyKey.value = null) }
  );
}

function statusTone(st) {
  switch (st) {
    case "done":
    case "online":
      return "ok";
    case "dead":
    case "failed":
    case "timeout":
    case "lease_expired":
      return "danger";
    case "pending":
    case "running":
    case "preempted":
      return "warn";
    default:
      return "muted";
  }
}

function priorityTone(p) {
  if (p >= 80) return "danger";
  if (p >= 60) return "warn";
  return "default";
}
</script>

<template>
  <div>
    <pf-topbar title="PlatFarm 任务调度 v0.2">
      <pf-theme-toggle></pf-theme-toggle>
      <pf-button variant="default" size="sm" @click="reloadAll">刷新</pf-button>
    </pf-topbar>

    <div class="pf-container">
      <pf-alert v-if="flash?.success" tone="ok">{{ flash.success }}</pf-alert>
      <pf-alert v-if="flash?.error" tone="danger">{{ flash.error }}</pf-alert>

      <!-- 多列 KPI 概览 -->
      <div class="pf-kpi-grid">
        <div class="pf-kpi">
          <div class="pf-kpi-label">待执行 / 运行中</div>
          <div class="pf-kpi-value text-amber-600">{{ stats.pending || 0 }} / {{ stats.running || 0 }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">已完成 (done)</div>
          <div class="pf-kpi-value text-emerald-600">{{ stats.done || 0 }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">死信 / 已取消</div>
          <div class="pf-kpi-value text-rose-600">{{ stats.dead || 0 }} / {{ stats.canceled || 0 }}</div>
        </div>
        <div class="pf-kpi">
          <div class="pf-kpi-label">频道 / Cron 计划</div>
          <div class="pf-kpi-value text-blue-600">{{ stats.channels || channels.length || 0 }} / {{ stats.schedules || schedules.length || 0 }}</div>
        </div>
        <div v-if="isSuperAdmin" class="pf-kpi">
          <div class="pf-kpi-label">在线容器节点</div>
          <div class="pf-kpi-value text-emerald-600">{{ stats.onlineWorkers || 0 }}</div>
        </div>
      </div>

      <!-- 主 Tab 切换 -->
      <div class="pf-tabs" role="tablist">
        <button type="button" class="pf-tab" :class="{ 'is-active': tab === 'jobs' }" @click="tab = 'jobs'">
          异步任务队列 ({{ jobs.length }})
        </button>
        <button type="button" class="pf-tab" :class="{ 'is-active': tab === 'schedules' }" @click="tab = 'schedules'">
          定时计划 ({{ schedules.length }})
        </button>
        <button type="button" class="pf-tab" :class="{ 'is-active': tab === 'channels' }" @click="tab = 'channels'">
          多频道治理 ({{ channels.length }})
        </button>
        <button v-if="isSuperAdmin" type="button" class="pf-tab" :class="{ 'is-active': tab === 'workers' }" @click="tab = 'workers'">
          多容器节点 ({{ workers.length }})
        </button>
      </div>

      <!-- Tab 1: 异步任务队列 -->
      <div v-if="tab === 'jobs'" class="pf-card flex flex-col gap-3">
        <div class="pf-toolbar">
          <select class="w-40" :value="currentStatus" @change="e => applyJobFilters(e.target.value, currentChannel)">
            <option value="">全部状态</option>
            <option value="pending">pending</option>
            <option value="running">running</option>
            <option value="done">done</option>
            <option value="dead">dead（死信）</option>
            <option value="canceled">canceled</option>
          </select>
          <select class="w-40" :value="currentChannel" @change="e => applyJobFilters(currentStatus, e.target.value)">
            <option value="">全部频道</option>
            <option v-for="ch in channels" :key="ch.name" :value="ch.name">{{ ch.name }}</option>
          </select>
          <pf-button
            v-if="(stats.dead || 0) > 0"
            variant="primary"
            size="sm"
            :disabled="busyKey === 'dlq'"
            @click="replayDLQ"
          >一键重放死信 ({{ stats.dead }})</pf-button>
          <span class="pf-muted ml-auto text-[13px]">展示 {{ jobs.length }} 条</span>
        </div>

        <div class="pf-table-scroll">
          <table class="pf-table">
            <thead>
              <tr>
                <th>ID</th>
                <th>频道 / 优先级</th>
                <th>类型 / 锁键</th>
                <th>Webhook</th>
                <th>状态 / 节点</th>
                <th>重试</th>
                <th>最近错误</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="j in jobs" :key="j.id">
                <td class="pf-muted">#{{ j.id }}</td>
                <td class="whitespace-nowrap">
                  <pf-badge tone="default">{{ j.channel || "default" }}</pf-badge>
                  <pf-badge :tone="priorityTone(j.priority)" class="ml-1">P{{ j.priority ?? 50 }}</pf-badge>
                  <pf-badge v-if="j.preemptible" tone="warn" class="ml-1">可抢占</pf-badge>
                </td>
                <td>
                  <div class="font-medium">{{ j.type }}</div>
                  <div v-if="j.dedupeKey || j.concurrencyKey" class="pf-muted text-[11px]">
                    <span v-if="j.dedupeKey">dedupe:{{ j.dedupeKey }}</span>
                    <span v-if="j.concurrencyKey" class="ml-1">lock:{{ j.concurrencyKey }}</span>
                  </div>
                </td>
                <td class="max-w-48 truncate" :title="j.webhook">{{ j.webhook }}</td>
                <td>
                  <span class="pf-dot" :data-tone="statusTone(j.status)">{{ j.status }}</span>
                  <div v-if="j.leaseOwner" class="pf-muted text-[11px]">{{ j.leaseOwner }}</div>
                </td>
                <td class="whitespace-nowrap">{{ j.attempts }} / {{ j.maxAttempts }}</td>
                <td class="max-w-48 truncate pf-muted" :title="j.lastError">{{ j.lastError || "-" }}</td>
                <td class="whitespace-nowrap space-x-1">
                  <pf-button variant="default" size="sm" @click="openJobRuns(j)">轨迹</pf-button>
                  <pf-button
                    v-if="j.status === 'dead' || j.status === 'failed' || j.status === 'canceled'"
                    variant="primary"
                    size="sm"
                    :disabled="busyKey === `job-${j.id}`"
                    @click="retryJob(j)"
                  >重试</pf-button>
                  <pf-button
                    v-if="j.status === 'pending' || j.status === 'running'"
                    variant="danger"
                    size="sm"
                    :disabled="busyKey === `job-${j.id}`"
                    @click="cancelJob(j)"
                  >取消</pf-button>
                </td>
              </tr>
              <tr v-if="!jobs.length">
                <td colspan="8"><span class="pf-muted">（暂无匹配的任务记录）</span></td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- Tab 2: 定时计划 -->
      <div v-if="tab === 'schedules'" class="pf-card flex flex-col gap-3">
        <div class="pf-toolbar">
          <h3 class="m-0 text-[15px] font-semibold">分布式 Cron 定时计划</h3>
          <pf-button variant="primary" size="sm" class="ml-auto" @click="showNewSchedule = !showNewSchedule">
            {{ showNewSchedule ? "收起表单" : "+ 新建定时计划" }}
          </pf-button>
        </div>

        <form v-if="showNewSchedule" class="pf-form grid grid-cols-3 gap-3 border-b pb-3" @submit.prevent="createSchedule">
          <label>名称<input v-model="newSched.name" required placeholder="daily-settlement" /></label>
          <label>Cron（5段）<input v-model="newSched.cron" required placeholder="0 2 * * *" /></label>
          <label>任务类型<input v-model="newSched.type" required placeholder="billing.settle" /></label>
          <label>所属频道
            <select v-model="newSched.channel">
              <option v-for="ch in channels" :key="ch.name" :value="ch.name">{{ ch.name }}</option>
            </select>
          </label>
          <label>时区<input v-model="newSched.timezone" placeholder="Asia/Shanghai" /></label>
          <label>优先级 (0-100)<input v-model.number="newSched.priority" type="number" min="0" max="100" /></label>
          <label>错失策略 (Misfire)
            <select v-model="newSched.misfirePolicy">
              <option value="fire_once">fire_once（补跑最近1次）</option>
              <option value="skip">skip（跳过历史错过窗口）</option>
            </select>
          </label>
          <label>重入策略 (Overlap)
            <select v-model="newSched.overlapPolicy">
              <option value="skip">skip（上次未完成则跳过）</option>
              <option value="replace">replace（抢占/替换旧任务）</option>
              <option value="allow">allow（允许并行）</option>
            </select>
          </label>
          <label>最大重试 / 超时(s)
            <div class="flex gap-2">
              <input v-model.number="newSched.maxAttempts" type="number" min="1" max="20" />
              <input v-model.number="newSched.timeoutSec" type="number" min="1" max="300" />
            </div>
          </label>
          <label class="col-span-2">目标 Webhook<input v-model="newSched.webhook" required placeholder="https://hooks.example.com/jobs" /></label>
          <label>Payload (JSON)<input v-model="newSched.payload" placeholder="{}" /></label>
          <div class="col-span-3 flex justify-end">
            <pf-button variant="primary" size="sm" type="submit" :disabled="busyKey === 'new-sched'">保存并启用</pf-button>
          </div>
        </form>

        <div class="pf-table-scroll">
          <table class="pf-table">
            <thead>
              <tr>
                <th>名称 / 类型</th>
                <th>频道 / 优先级</th>
                <th>Cron / 时区</th>
                <th>策略 (Misfire / Overlap)</th>
                <th>状态</th>
                <th>下次执行</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="sc in schedules" :key="sc.id">
                <td>
                  <div class="font-medium">{{ sc.name }}</div>
                  <div class="pf-muted text-[11px]">{{ sc.type }}</div>
                </td>
                <td class="whitespace-nowrap">
                  <pf-badge tone="default">{{ sc.channel || "default" }}</pf-badge>
                  <pf-badge :tone="priorityTone(sc.priority)" class="ml-1">P{{ sc.priority ?? 50 }}</pf-badge>
                </td>
                <td class="whitespace-nowrap">
                  <span class="pf-code">{{ sc.cron }}</span>
                  <div class="pf-muted text-[11px]">{{ sc.timezone || "UTC" }}</div>
                </td>
                <td class="whitespace-nowrap text-[12px]">{{ sc.misfirePolicy || "fire_once" }} / {{ sc.overlapPolicy || "skip" }}</td>
                <td><pf-badge :tone="sc.enabled ? 'ok' : 'default'">{{ sc.enabled ? "启用" : "停用" }}</pf-badge></td>
                <td class="pf-muted whitespace-nowrap">{{ sc.nextRunAt || "-" }}</td>
                <td class="whitespace-nowrap space-x-1">
                  <pf-button variant="primary" size="sm" :disabled="busyKey === `sc-trig-${sc.id}`" @click="triggerSchedule(sc)">立即执行</pf-button>
                  <pf-button variant="default" size="sm" :disabled="busyKey === `sc-${sc.id}`" @click="toggleSchedule(sc)">{{ sc.enabled ? "停用" : "启用" }}</pf-button>
                  <pf-button variant="danger" size="sm" :disabled="busyKey === `sc-del-${sc.id}`" @click="deleteSchedule(sc)">删除</pf-button>
                </td>
              </tr>
              <tr v-if="!schedules.length">
                <td colspan="7"><span class="pf-muted">（暂无定时调度计划）</span></td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- Tab 3: 多频道治理 -->
      <div v-if="tab === 'channels'" class="pf-card flex flex-col gap-3">
        <div class="pf-toolbar">
          <h3 class="m-0 text-[15px] font-semibold">多频道队列与并发限流治理</h3>
          <pf-button variant="primary" size="sm" class="ml-auto" @click="showNewChannel = !showNewChannel">
            {{ showNewChannel ? "收起表单" : "+ 新建 / 编辑频道" }}
          </pf-button>
        </div>

        <form v-if="showNewChannel" class="pf-form grid grid-cols-4 gap-3 border-b pb-3" @submit.prevent="saveChannel">
          <label>频道名<input v-model="newChan.name" required placeholder="critical / sync / email" /></label>
          <label>说明<input v-model="newChan.description" placeholder="核心交易回调频道" /></label>
          <label>全局最大并发<input v-model.number="newChan.maxConcurrency" type="number" min="1" max="256" /></label>
          <label>每分钟限流 (0不限)<input v-model.number="newChan.rateLimitPerMin" type="number" min="0" /></label>
          <label>默认超时 (s)<input v-model.number="newChan.defaultTimeoutSec" type="number" min="1" max="300" /></label>
          <label>默认最大重试<input v-model.number="newChan.defaultMaxAttempts" type="number" min="1" max="20" /></label>
          <label>退避策略
            <select v-model="newChan.backoffStrategy">
              <option value="exponential">exponential（指数）</option>
              <option value="linear">linear（线性）</option>
              <option value="fixed">fixed（固定）</option>
            </select>
          </label>
          <label>基础退避 (s)<input v-model.number="newChan.baseBackoffSec" type="number" min="5" max="86400" /></label>
          <div class="col-span-4 flex justify-end">
            <pf-button variant="primary" size="sm" type="submit" :disabled="busyKey === 'new-chan'">保存频道</pf-button>
          </div>
        </form>

        <div class="pf-table-scroll">
          <table class="pf-table">
            <thead>
              <tr>
                <th>频道名</th>
                <th>状态</th>
                <th>队列深度 (待 / 跑 / 死信)</th>
                <th>全局并发上限</th>
                <th>限流 (/min)</th>
                <th>默认策略 (超时 / 重试 / 退避)</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="ch in channels" :key="ch.name">
                <td>
                  <div class="font-medium">{{ ch.name }}</div>
                  <div class="pf-muted text-[11px]">{{ ch.description || "-" }}</div>
                </td>
                <td><pf-badge :tone="ch.paused ? 'warn' : 'ok'">{{ ch.paused ? "已暂停" : "消费中" }}</pf-badge></td>
                <td class="whitespace-nowrap">{{ ch.pendingCount }} / {{ ch.runningCount }} / <span class="text-rose-600">{{ ch.deadCount }}</span></td>
                <td>{{ ch.maxConcurrency }}</td>
                <td>{{ ch.rateLimitPerMin > 0 ? ch.rateLimitPerMin : "不限" }}</td>
                <td class="whitespace-nowrap text-[12px]">{{ ch.defaultTimeoutSec }}s · {{ ch.defaultMaxAttempts }}次 · {{ ch.backoffStrategy }}({{ ch.baseBackoffSec }}s)</td>
                <td class="whitespace-nowrap space-x-1">
                  <pf-button variant="default" size="sm" @click="editChannel(ch)">编辑</pf-button>
                  <pf-button variant="default" size="sm" :disabled="busyKey === `ch-${ch.name}`" @click="toggleChannel(ch)">
                    {{ ch.paused ? "恢复" : "暂停" }}
                  </pf-button>
                  <pf-button
                    v-if="ch.name !== 'default'"
                    variant="danger"
                    size="sm"
                    :disabled="busyKey === `ch-del-${ch.name}`"
                    @click="deleteChannel(ch)"
                  >删除</pf-button>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- Tab 4: 多容器节点 -->
      <div v-if="tab === 'workers' && isSuperAdmin" class="pf-card flex flex-col gap-3">
        <div class="flex items-center justify-between">
          <h3 class="m-0 text-[15px] font-semibold">多容器 Worker 节点心跳监控</h3>
          <span class="pf-muted text-[13px]">共注册 {{ workers.length }} 个节点（在线 {{ stats.onlineWorkers || 0 }}）</span>
        </div>
        <div class="pf-table-scroll">
          <table class="pf-table">
            <thead>
              <tr>
                <th>Worker ID</th>
                <th>主机 / 容器</th>
                <th>订阅频道 (JOBS_CHANNELS)</th>
                <th>活跃任务 / 并发上限</th>
                <th>状态</th>
                <th>最近心跳</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="w in workers" :key="w.workerId">
                <td><span class="pf-code">{{ w.workerId }}</span></td>
                <td>{{ w.hostname || "-" }}</td>
                <td><pf-badge tone="default">{{ w.channels }}</pf-badge></td>
                <td>{{ w.activeJobs }} / {{ w.maxWorkers }}</td>
                <td><span class="pf-dot" :data-tone="w.online ? 'ok' : 'muted'">{{ w.online ? "online" : w.status }}</span></td>
                <td class="pf-muted whitespace-nowrap">{{ w.lastHeartbeatAt }}</td>
              </tr>
              <tr v-if="!workers.length">
                <td colspan="6"><span class="pf-muted">（暂无已注册 Worker 节点）</span></td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- 执行轨迹详情卡片（点击任务“轨迹”后展示） -->
      <div v-if="runsDialogJob" class="pf-card flex flex-col gap-3">
        <div class="flex items-center justify-between">
          <h3 class="m-0 text-[15px] font-semibold">任务 #{{ runsDialogJob.id }} ({{ runsDialogJob.type }}) 执行轨迹</h3>
          <pf-button variant="default" size="sm" @click="runsDialogJob = null">关闭</pf-button>
        </div>
        <div v-if="runsLoading" class="pf-muted text-[13px]">加载中...</div>
        <pf-alert v-else-if="runsError" tone="danger">{{ runsError }}</pf-alert>
        <div v-else class="pf-table-scroll">
          <table class="pf-table">
            <thead>
              <tr>
                <th>Run ID</th>
                <th>第 N 次</th>
                <th>执行节点</th>
                <th>状态</th>
                <th>HTTP</th>
                <th>耗时 (ms)</th>
                <th>响应 / 错误</th>
                <th>开始时间</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="r in runsList" :key="r.id">
                <td class="pf-muted">#{{ r.id }}</td>
                <td>#{{ r.attempt }}</td>
                <td><span class="pf-code">{{ r.workerId || "-" }}</span></td>
                <td><span class="pf-dot" :data-tone="statusTone(r.status)">{{ r.status }}</span></td>
                <td>{{ r.httpStatus || "-" }}</td>
                <td>{{ r.durationMs }} ms</td>
                <td class="max-w-64 truncate pf-muted" :title="r.error || r.responseSnippet">{{ r.error || r.responseSnippet || "-" }}</td>
                <td class="pf-muted whitespace-nowrap">{{ r.startedAt }}</td>
              </tr>
              <tr v-if="!runsList.length">
                <td colspan="8"><span class="pf-muted">（暂无执行历史记录）</span></td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
    </div>
  </div>
</template>
