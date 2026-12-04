export function formatAbs(iso) {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return String(iso);
  const pad = (x) => String(x).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

export function formatNum(n) {
  if (n == null || Number.isNaN(Number(n))) return "—";
  return Number(n).toLocaleString("zh-CN");
}

export async function confirmDanger(msg) {
  if (typeof pfConfirm === "function") return pfConfirm(msg, { danger: true });
  return window.confirm(msg);
}

export function toastOk(msg) {
  if (typeof pfToast === "function") pfToast(msg, "ok");
}
