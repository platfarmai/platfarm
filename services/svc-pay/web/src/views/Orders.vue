<script setup>
import { ref, computed, onMounted, onUnmounted } from "vue";
import { api } from "../api.js";
import { yuan, when, stateTone } from "../utils.js";
import Field from "../components/Field.vue";

const err = ref("");
const orders = ref([]);
const keyword = ref("");
const stateFilter = ref("");
const canRefund = ref(false); // 协助退款只有平台管理员能用，后端告诉我们当前账号行不行

const orderStates = { created: "待下单", paying: "待付款", success: "已支付", failed: "失败", closed: "已关闭" };
const refundStates = { none: "—", partial: "部分退款", full: "已全额退" };
const refundRowStates = { created: "提交中", processing: "处理中", success: "成功", failed: "失败", closed: "已关闭" };
const refundSources = { api: "商户接口", admin: "平台代退" };
const wayNames = {
  WX_JSAPI: "微信 JSAPI",
  WX_LITE: "微信小程序",
  WX_NATIVE: "微信扫码",
  WX_H5: "微信 H5",
  ALI_JSAPI: "支付宝生活号",
  ALI_QR: "支付宝扫码",
  ALI_WAP: "支付宝手机网页",
  ALI_PC: "支付宝电脑网页",
};

const filtered = computed(() => {
  const q = keyword.value.trim().toLowerCase();
  return orders.value.filter((o) => {
    if (stateFilter.value && o.state !== stateFilter.value) return false;
    if (!q) return true;
    return [o.payOrderId, o.mchOrderNo, o.mchNo, o.channelOrderNo, o.subject].some((v) => (v || "").toLowerCase().includes(q));
  });
});

async function load() {
  err.value = "";
  try {
    const r = await api("GET", "/admin/orders");
    orders.value = r.items || [];
    canRefund.value = !!r.canRefund;
  } catch (e) {
    err.value = e.message || String(e);
  }
}
// 悬停看逐级明细（下单时的快照，支付成功后才入账）。
const shares = (o) => (o.agentShares || []).map((s) => `${s.level} 级 ${s.agentNo}：${yuan(s.amount)}`).join("\n");

// ── 协助退款（平台管理员代商户退款）──
const refunding = ref(""); // 展开了退款面板的支付单号
const refundInfo = ref(null); // GET /admin/orders/:id/refunds：{ items, refundable, notifyUrlSet, notifyEnabled, merchantState, appState, settleState }
const refundForm = ref({ requestId: "", amountYuan: "", reason: "", confirmYuan: "" });
const refundBusy = ref(false);
const refundMsg = ref("");
const refundErr = ref("");
let pollTimer = null;

// 每次打开面板生成一个 requestId：重复点击、超时重试都用同一个，服务端据此只退一笔；退成功后才换新的。
const newRequestId = () =>
  typeof crypto !== "undefined" && crypto.randomUUID
    ? crypto.randomUUID()
    : [Date.now().toString(16), Math.random().toString(16).slice(2, 10), Math.random().toString(16).slice(2, 10)].join("-");
const refundableOf = (o) => Math.max(0, Number(o.amount || 0) - Number(o.refundAmount || 0));
const showRefundButton = (o) => o.state === "success" && (canRefund.value || Number(o.refundAmount) > 0);
const refundButtonLabel = (o) => (canRefund.value && refundableOf(o) > 0 ? "退款" : "退款记录");
const refundFen = computed(() => Math.round(Number(refundForm.value.amountYuan) * 100));
const confirmFen = computed(() => Math.round(Number(refundForm.value.confirmYuan) * 100));
const reasonBytes = computed(() => new TextEncoder().encode(refundForm.value.reason.trim()).length);
const refundReason = computed(() => refundForm.value.reason.trim());
const refundReady = computed(() => {
  const info = refundInfo.value;
  if (!info || !canRefund.value || info.settleState === "pending") return false;
  const f = refundFen.value;
  return Number.isFinite(f) && f > 0 && f <= info.refundable &&
    [...refundReason.value].length >= 2 && reasonBytes.value <= 80 &&
    refundForm.value.confirmYuan !== "" && confirmFen.value === f;
});
const hasOpenRefund = (info) => (info?.items || []).some((r) => r.state === "created" || r.state === "processing");

function stopPoll() {
  if (pollTimer) {
    clearTimeout(pollTimer);
    pollTimer = null;
  }
}
async function loadRefundInfo(o) {
  refundInfo.value = await api("GET", `/admin/orders/${encodeURIComponent(o.payOrderId)}/refunds`);
}
async function openRefund(o) {
  stopPoll();
  if (refunding.value === o.payOrderId) {
    refunding.value = "";
    return;
  }
  refunding.value = o.payOrderId;
  refundInfo.value = null;
  refundMsg.value = "";
  refundErr.value = "";
  try {
    await loadRefundInfo(o);
    refundForm.value = { requestId: newRequestId(), amountYuan: yuan(refundInfo.value.refundable), reason: "", confirmYuan: "" };
    if (hasOpenRefund(refundInfo.value)) pollRefunds(o);
  } catch (e) {
    refundErr.value = e.message || String(e);
  }
}
// 渠道的退款要等一会儿才有结果（实测约 2 分钟）：每 5 秒查一次，最长 3 分钟，之后由后台任务继续推进。
function pollRefunds(o, left = 36) {
  stopPoll();
  pollTimer = setTimeout(async () => {
    if (refunding.value !== o.payOrderId) return;
    try {
      await loadRefundInfo(o);
    } catch {
      // 网络抖动，下一轮再试
    }
    if (hasOpenRefund(refundInfo.value) && left > 1) {
      pollRefunds(o, left - 1);
      return;
    }
    if (hasOpenRefund(refundInfo.value)) {
      refundMsg.value = "退款还在处理中（渠道还没给出结果）。后台每分钟会自动查询，稍后再点这笔订单的「退款」查看。";
    }
    load();
  }, 5000);
}
async function submitRefund(o) {
  if (!refundReady.value || refundBusy.value) return;
  const money = yuan(refundFen.value);
  if (!(await pfConfirm(`确认给商户 ${o.mchNo} 退回 ¥${money}？退出去的钱收不回来。`, { danger: true }))) return;
  refundBusy.value = true;
  refundErr.value = "";
  refundMsg.value = "";
  try {
    const r = await api("POST", `/admin/orders/${encodeURIComponent(o.payOrderId)}/refund`, {
      requestId: refundForm.value.requestId,
      amount: refundFen.value,
      reason: refundReason.value,
    });
    const state = r.refund?.state;
    refundMsg.value = r.idempotent
      ? "这笔退款之前已经提交过（重复提交不会多退）。"
      : state === "success"
        ? `已退款 ¥${money}。`
        : `退款已提交 ¥${money}，渠道处理中，下面的记录会自动更新。`;
    if (r.merchantNotify === "off") refundMsg.value += " 注意：协助退款目前不会通知商户，商户的订单系统不会知道钱已经退了，请线下告知商户。";
    else if (r.merchantNotify === "none") refundMsg.value += " 注意：这笔订单没有通知地址，商户的系统收不到退款通知，请线下告知商户。";
    refundForm.value = { requestId: newRequestId(), amountYuan: "", reason: "", confirmYuan: "" };
    await loadRefundInfo(o);
    refundForm.value.amountYuan = yuan(refundInfo.value.refundable);
    if (hasOpenRefund(refundInfo.value)) pollRefunds(o);
    await load();
  } catch (e) {
    // 失败时保留 requestId：网络超时后再点一次，仍是同一笔，不会多退。
    refundErr.value = e.message || String(e);
  } finally {
    refundBusy.value = false;
  }
}

onMounted(load);
onUnmounted(stopPoll);
</script>

<template>
  <div class="flex flex-col gap-3">
    <pf-alert v-if="err" tone="danger">{{ err }}</pf-alert>

    <div class="pf-card flex flex-col gap-2">
      <h2 class="m-0 text-[16px] font-semibold">第一次接入按这四步走</h2>
      <p class="pf-muted m-0">
        <b>① 商户</b>：先建一个「服务商」（你自己），再建「商户」（要收款的店家） →
        <b>② 进件审核</b>：没有微信特约商户号的，在这里填资料提交给微信签约拿号；已经有号的跳过 →
        <b>③ 应用·通道</b>：给服务商填一次证书密钥、给商户填特约商户号，再建应用并打开支付方式 →
        <b>④ 下单收款</b>：业务系统调用开放 API 下单，所有交易都会出现在下面的列表里。
      </p>
      <p class="pf-muted m-0">
        其余页签按需启用：有业务员/渠道商返点看<b>代理商·分润</b>；要把一笔钱分给供应商或平台抽成看<b>分账·台账</b>；走微信收付通归集看<b>提现·余额</b>；财务核对每日账单看<b>对账</b>。
      </p>
    </div>

    <div class="grid grid-cols-2 gap-3">
      <Field label="搜索单号 / 商户" hint="在最近 100 笔订单里按支付单号（P 开头）、商户订单号、商户号、渠道交易号或商品标题过滤；对账页查差异时把「本地单号」贴进来即可定位。">
        <input v-model="keyword" class="pf-input" placeholder="输入 P... 支付单号、商户订单号或商户号" />
      </Field>
      <Field label="订单状态" hint="只看某一种状态的订单。顾客刚拉起收银台还没付是「待付款」，付完收到微信/支付宝确认后变成「已支付」。">
        <select v-model="stateFilter" class="pf-input">
          <option value="">全部状态</option>
          <option v-for="(label, code) in orderStates" :key="code" :value="code">{{ label }}（{{ code }}）</option>
        </select>
      </Field>
    </div>

    <div class="pf-card flex flex-col gap-3">
      <table class="pf-table">
        <thead>
          <tr>
            <th>支付单号</th><th>商户订单号</th><th>商户</th><th>金额</th><th>方式</th><th>状态</th><th>退款</th><th>代理分润</th><th>创建时间</th><th></th>
          </tr>
        </thead>
        <tbody>
          <template v-for="o in filtered" :key="o.payOrderId">
            <tr>
              <td><span class="pf-code">{{ o.payOrderId }}</span></td>
              <td><span class="pf-code">{{ o.mchOrderNo }}</span></td>
              <td><span class="pf-code">{{ o.mchNo }}</span></td>
              <td>{{ yuan(o.amount) }}</td>
              <td>{{ wayNames[o.wayCode] || o.wayCode }}</td>
              <td><span class="pf-dot" :data-tone="stateTone(o.state)">{{ orderStates[o.state] || o.state }}</span></td>
              <td>{{ o.refundState === "partial" ? `已退 ${yuan(o.refundAmount)}` : (refundStates[o.refundState] || o.refundState) }}</td>
              <td :title="shares(o)">{{ o.agentAmount ? yuan(o.agentAmount) : "—" }}</td>
              <td>{{ when(o.createdAt) }}</td>
              <td>
                <pf-button v-if="showRefundButton(o)" size="sm" :variant="refunding === o.payOrderId ? 'primary' : 'default'" @click="openRefund(o)">
                  {{ refunding === o.payOrderId ? "收起" : refundButtonLabel(o) }}
                </pf-button>
              </td>
            </tr>
            <tr v-if="refunding === o.payOrderId">
              <td colspan="10">
                <div class="flex flex-col gap-3">
                  <pf-alert v-if="refundErr" :key="'e-' + refundErr" tone="danger">{{ refundErr }}</pf-alert>
                  <pf-alert v-if="refundMsg" :key="'m-' + refundMsg" tone="ok">{{ refundMsg }}</pf-alert>
                  <pf-spinner v-if="!refundInfo && !refundErr"></pf-spinner>
                  <template v-if="refundInfo">
                    <p class="m-0">
                      订单 <span class="pf-code">{{ o.payOrderId }}</span> · 商户 <span class="pf-code">{{ o.mchNo }}</span> ·
                      订单金额 {{ yuan(o.amount) }} 元 · <b>还能退 {{ yuan(refundInfo.refundable) }} 元</b>
                      <span v-if="refundInfo.merchantState === 'disabled'" class="pf-dot" data-tone="warn">商户已停用</span>
                      <span v-if="refundInfo.appState === 'disabled'" class="pf-dot" data-tone="warn">应用已停用</span>
                    </p>
                    <p v-if="refundInfo.merchantState === 'disabled' || refundInfo.appState === 'disabled'" class="pf-muted m-0">
                      商户或应用已被停用，商户自己的系统退不了款；平台仍可以代退，不受停用影响。
                    </p>
                    <pf-alert v-if="refundInfo.settleState === 'pending'" tone="warn">订单正在确认结算，结算完成后才能退款，请稍后再来。</pf-alert>
                    <pf-alert v-if="canRefund && refundInfo.refundable > 0 && refundInfo.notifyEnabled === false" tone="warn">
                      协助退款目前<b>不会通知商户</b>：退款成功后商户的订单系统不会知道钱已经退了，会一直显示「已支付」。退完请线下告知商户。
                    </pf-alert>
                    <pf-alert v-else-if="canRefund && refundInfo.refundable > 0 && !refundInfo.notifyUrlSet" tone="warn">
                      这笔订单没有通知地址：退款成功后商户的系统<b>收不到退款通知</b>，它的订单系统会一直显示「已支付」。退完请线下告知商户。
                    </pf-alert>

                    <template v-if="canRefund && refundInfo.refundable > 0 && refundInfo.settleState !== 'pending'">
                      <div class="grid grid-cols-3 gap-3">
                        <Field label="退款金额（元）" required hint="默认是全部可退金额，改小就是部分退款。">
                          <input v-model="refundForm.amountYuan" class="pf-input" type="number" min="0.01" step="0.01" :max="yuan(refundInfo.refundable)" />
                        </Field>
                        <Field label="退款原因" required>
                          <input v-model="refundForm.reason" class="pf-input" placeholder="例如 客户重复付款" />
                          <template #hint>
                            原因会随退款消息展示给<b>付款人</b>，写简短、对外可见的说明。至少 2 个字，最长 80 字节（约 26 个汉字），现在 {{ reasonBytes }}/80。
                          </template>
                        </Field>
                        <Field label="再输入一遍退款金额确认" required hint="防止手滑。要和左边的退款金额一致才能点确认。">
                          <input v-model="refundForm.confirmYuan" class="pf-input" type="number" min="0.01" step="0.01" placeholder="例如 0.01" />
                        </Field>
                      </div>
                      <div class="flex items-center gap-2 flex-wrap">
                        <pf-button variant="danger" size="sm" :loading="refundBusy" :disabled="!refundReady" @click="submitRefund(o)">确认退款</pf-button>
                        <span class="pf-muted">退出去的钱收不回来。重复点击或网络超时后再点，不会多退。</span>
                      </div>
                    </template>
                    <p v-else-if="!canRefund" class="pf-muted m-0">当前账号只能查看退款记录；协助退款只有平台管理员可以操作。</p>
                    <p v-else-if="refundInfo.refundable <= 0 && refundInfo.settleState !== 'pending'" class="pf-muted m-0">这笔订单已经没有可退的金额了。</p>

                    <table v-if="refundInfo.items.length" class="pf-table">
                      <thead>
                        <tr><th>退款单号</th><th>金额</th><th>状态</th><th>来源</th><th>操作人</th><th>原因</th><th>时间</th><th>渠道反馈</th></tr>
                      </thead>
                      <tbody>
                        <tr v-for="r in refundInfo.items" :key="r.refundOrderId">
                          <td><span class="pf-code">{{ r.mchRefundNo }}</span></td>
                          <td>{{ yuan(r.refundAmount) }}</td>
                          <td><span class="pf-dot" :data-tone="stateTone(r.state)">{{ refundRowStates[r.state] || r.state }}</span></td>
                          <td>{{ refundSources[r.source] || r.source }}</td>
                          <td>{{ r.createdBy || "—" }}</td>
                          <td>{{ r.reason || "—" }}</td>
                          <td>{{ when(r.successAt || r.createdAt) }}</td>
                          <td>
                            <span v-if="r.errCode === 'ABNORMAL'" class="text-danger">退到银行卡失败，需要在微信商户平台人工处理</span>
                            <span v-else-if="r.errMsg || r.errCode">{{ r.errCode }} {{ r.errMsg }}</span>
                            <span v-else class="pf-muted">—</span>
                          </td>
                        </tr>
                      </tbody>
                    </table>
                    <p v-else class="pf-muted m-0">这笔订单还没有退款记录。</p>
                  </template>
                </div>
              </td>
            </tr>
          </template>
          <tr v-if="!filtered.length">
            <td colspan="10"><span class="pf-muted">{{ orders.length ? "没有匹配的订单" : "暂无订单（完成上面三步配置后，由业务系统调用 POST /api/pay/v1/orders 下单）" }}</span></td>
          </tr>
        </tbody>
      </table>
      <p class="pf-muted m-0">
        金额单位是元。<b>支付单号</b>是本系统生成的唯一单号（对账差异里的「本地单号」就是它）；<b>商户订单号</b>是商家业务系统自己传过来的单号。鼠标悬停在「代理分润」数字上可看各级代理商分别分到多少。
      </p>
      <p class="pf-muted m-0">
        <b>退款</b>：商户的业务系统可以自己调用退款接口；商户没有开发能力、系统故障或已被停用时，平台管理员可以点已支付订单右边的「退款」代商户退。
        退款在渠道侧通常要 1–3 分钟才有结果，面板会自动刷新；退款结果也会推送给商户的通知地址（订单有通知地址的话）。
      </p>
    </div>
  </div>
</template>
