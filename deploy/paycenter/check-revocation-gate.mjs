// Live end-to-end check of the gateway's token-revocation gate (see kong-revocation-fix.sh for the story).
// Logs in as admin, calls a protected route, logs out (revokes ONLY that token: no user-level cutoff), calls again with the same token.
//   node check-revocation-gate.mjs baseline   -> report what happens (before a fix: the revoked token is still accepted)
//   node check-revocation-gate.mjs expect     -> assert the gateway rejects the revoked token with 401 "token revoked"
// Reads deploy/keys/apipay-admin-password.txt (gitignored). Does not touch any data; the tokens it creates it logs out itself.
import https from "node:https";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
const mode = process.argv[2] || "baseline";
const HOST = "apipay.sanrun.fun", IP = "120.77.18.50";
const agent = new https.Agent({ keepAlive: true, lookup: (h, o, cb) => (o && o.all ? cb(null, [{ address: IP, family: 4 }]) : cb(null, IP, 4)) });
function once(method, path, token, body) {
  return new Promise((resolve, reject) => {
    const payload = body === undefined ? null : Buffer.from(JSON.stringify(body));
    const headers = { Accept: "application/json" };
    if (payload) { headers["Content-Type"] = "application/json"; headers["Content-Length"] = payload.length; }
    if (token) headers.Authorization = "Bearer " + token;
    const req = https.request({ host: HOST, servername: HOST, port: 443, method, path, headers, agent, timeout: 30000 }, (res) => {
      const chunks = []; res.on("data", (c) => chunks.push(c));
      res.on("end", () => resolve({ status: res.statusCode, text: Buffer.concat(chunks).toString("utf8") }));
    });
    req.on("timeout", () => req.destroy(new Error("timeout")));
    req.on("error", reject);
    if (payload) req.write(payload);
    req.end();
  });
}
async function call(method, path, token, body) {
  for (let i = 1; ; i++) { try { return await once(method, path, token, body); } catch (e) { if (i >= 5) return { status: 0, text: e.message }; await new Promise((r) => setTimeout(r, 2000)); } }
}
const j = (r) => { try { return JSON.parse(r.text); } catch { return {}; } };
const pw = readFileSync(fileURLToPath(new URL("../keys/apipay-admin-password.txt", import.meta.url)), "utf8").trim();
const login = async () => j(await call("POST", "/auth/login", null, { username: "admin", password: pw })).accessToken;
const PROTECTED = "/api/pay/admin/orders"; // svc-pay-protected: the service only checks the signature, so only the gate can reject a revoked token
let fail = 0;
const check = (name, ok, extra = "") => { if (!ok) fail++; console.log(`${ok ? "PASS" : "FAIL"}  ${name}${extra ? "  — " + extra : ""}`); };

const a = await login();
if (!a) { console.log("login failed"); process.exit(1); }
const r1 = await call("GET", PROTECTED, a);
check("fresh token is accepted on a protected route", r1.status === 200, `HTTP ${r1.status}`);
const lo = await call("POST", "/auth/logout", a, {});
check("logout (revokes only this token)", lo.status === 200, `HTTP ${lo.status}`);
const r2 = await call("GET", PROTECTED, a);
const rejected = r2.status === 401 && r2.text.includes("token revoked");
console.log(`INFO  revoked token on the protected route: HTTP ${r2.status} ${r2.text.slice(0, 80).replace(/\s+/g, " ")}`);
if (mode === "expect") check("gate rejects the revoked token with 401 'token revoked'", rejected, `HTTP ${r2.status}`);
else console.log(`INFO  baseline: the gate ${rejected ? "ALREADY rejects" : "does NOT reject"} a revoked token`);

const b = await login();
const r3 = await call("GET", PROTECTED, b);
check("a new token issued afterwards is accepted", r3.status === 200, `HTTP ${r3.status}`);
const r4 = await call("GET", "/api/pay/portal/applyments?mchNo=Ma876790c7b6e155f616b", b);
check("operator view-as portal route still works with it", r4.status === 200, `HTTP ${r4.status}`);
const me = await call("GET", "/auth/me", b);
check("auth /me works with it", me.status === 200, `HTTP ${me.status}`);
await call("POST", "/auth/logout", b, {}); // tidy up the token this script created
console.log(fail ? `\n${fail} check(s) FAILED` : "\nall checks passed");
process.exit(fail ? 1 : 0);
