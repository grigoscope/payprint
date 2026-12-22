// PayPrint browser client. Vanilla JS, no build step.
import { FlatScene } from "./flatscene.js";
import { networkId, signCommitment, selfTest, ed25519Supported } from "./commitment.js";
import { createKey, loadKey } from "./keystore.js";
import { connectWallet, signInWallet } from "./wallet.js";

const $ = (id) => document.getElementById(id);
const ACTIVE = ["ready", "printing", "paused"];
const STOPPABLE = [...ACTIVE, "awaiting_signature"];
const CURRENT_KEY = "payprint.currentJob";

const state = {
  info: null,
  models: {},       // model -> quote {layers, deposit}
  job: null,
  quote: null,      // layers as priced when the job was created; the client signs only these amounts
  key: null,        // { privateKey, publicHex }
  netId: null,
  paying: false,
  lastSigned: 0,
  printingIndex: 0,
  events: null,
  busy: false,
  wallet: null,     // connected wallet account (G...), if any
  jobPayer: null,   // wallet account that funds the current job; null: demo payer
};

const payerMode = () => document.querySelector('input[name="payer"]:checked')?.value || "demo";

// Three.js view; falls back to a 2D profile if WebGL is unavailable.
let scene;
try {
  const { PrintScene } = await import("./scene.js");
  scene = new PrintScene($("scene"));
} catch (e) {
  console.warn("3D view unavailable, using 2D fallback:", e);
  $("scene").innerHTML = "";
  scene = new FlatScene($("scene"));
  document.querySelector(".drag-hint")?.remove();
}

// ---------- formatting (integers only) ----------
const STROOPS = 10_000_000n;
function xlm(stroops) {
  if (stroops === undefined || stroops === null) return "-";
  const v = BigInt(stroops);
  const whole = v / STROOPS, frac = (v % STROOPS).toString().padStart(7, "0").replace(/0+$/, "");
  return `${whole}${frac ? "." + frac : ""} XLM`;
}
const fmt = (s) => `${xlm(s)}<small>${Number(s).toLocaleString("en-US")} stroops</small>`;
const short = (h) => (h ? `${h.slice(0, 8)}…${h.slice(-6)}` : "");

// ---------- API ----------
class ApiError extends Error {
  constructor(status, body) {
    super(body?.error || `HTTP ${status}`);
    this.status = status;
    this.code = body?.code;
    this.body = body;
  }
}

async function api(method, path, body) {
  let resp;
  try {
    resp = await fetch(path, {
      method,
      headers: body ? { "Content-Type": "application/json" } : {},
      body: body ? JSON.stringify(body) : undefined,
    });
  } catch (e) {
    throw new Error(`Server unreachable: ${e.message}`);
  }
  const data = await resp.json().catch(() => null);
  if (!resp.ok) throw new ApiError(resp.status, data);
  return data;
}

function banner(msg, kind = "error") {
  const b = $("banner");
  if (!msg) { b.hidden = true; return; }
  b.className = "banner" + (kind === "info" ? " info" : "");
  b.innerHTML = msg;
  b.hidden = false;
}

// ---------- rendering ----------
function render() {
  const j = state.job;
  const info = state.info;
  const busy = state.busy;
  const walletMode = payerMode() === "wallet";
  $("startBtn").disabled = busy || !info || !!(j && j.state !== "closed") || state.watchOnly || (walletMode && !state.wallet);
  $("startBtn").hidden = !!j;
  $("startBtn").textContent = walletMode && !state.wallet ? "Connect a wallet to start" : walletMode ? "Sign deposit in wallet and start" : "Deposit and start printing";
  $("newBtn").hidden = !(j && j.state === "closed") || state.watchOnly;
  $("stopBtn").hidden = !j || !STOPPABLE.includes(j.state);
  $("stopBtn").disabled = busy || !j || !STOPPABLE.includes(j.state) || state.watchOnly;
  const locked = busy || !!(j && j.state !== "closed") || state.watchOnly;
  $("model").disabled = locked;
  for (const b of document.querySelectorAll("#modelCards button")) {
    b.disabled = locked;
    b.classList.toggle("on", b.dataset.model === $("model").value);
    b.setAttribute("aria-checked", String(b.dataset.model === $("model").value));
  }
  $("payerBox").hidden = !(info && info.wallet);
  for (const r of document.querySelectorAll('input[name="payer"]')) {
    r.disabled = locked;
    r.closest("label").hidden = locked && !r.checked; // disabled radios all look alike: show only the chosen one
  }
  $("walletBox").hidden = !walletMode;
  $("connectBtn").hidden = locked && !!state.wallet;
  $("connectBtn").disabled = busy;
  $("connectBtn").textContent = state.wallet ? "Switch account" : "Connect wallet";
  $("fundBtn").hidden = !state.wallet || locked;
  $("fundBtn").disabled = busy;
  $("walletStatus").innerHTML = state.wallet
    ? `Connected: <code>${state.wallet}</code>. The deposit comes from this account; it needs the deposit plus about 1 XLM for fees and reserves.`
    : "Not connected. Install Varial (formerly Freighter), switch it to Testnet, then connect.";
  // close_start: from the wallet that funded the job, or the demo payer.
  const canCloseStart = state.jobPayer ? state.wallet === state.jobPayer : !!info?.demo;
  $("closeStartBtn").disabled = busy || !j || !ACTIVE.includes(j.state) || state.watchOnly || !canCloseStart;
  $("demoBox").hidden = !(info && (info.demo || state.jobPayer));
  $("closeStartBtn").textContent = state.jobPayer ? "Sign close_start in my wallet" : "Demo: payer calls close_start";

  if (!j) {
    const q = state.models[$("model").value];
    $("layerNow").textContent = 0;
    $("layerTotal").textContent = q ? q.layers.length : 0;
    setBadge("idle");
    for (const id of ["deposit", "paid", "charged", "remaining", "paidLayers", "nextAmount"]) $(id).textContent = "-";
    $("links").innerHTML = "";
    $("progressPaid").style.width = $("progressPrinted").style.width = "0";
    $("closeStartWarn").hidden = true;
    return;
  }
  $("layerNow").textContent = j.printed_layers;
  $("layerTotal").textContent = j.layer_count;
  setBadge(j.state, j.reason);
  $("deposit").innerHTML = fmt(j.deposit);
  $("paid").innerHTML = fmt(j.paid);
  $("charged").innerHTML = fmt(j.charged ?? j.paid) + (j.charged < j.paid ? "<small>aborted layer not charged</small>" : "");
  $("remaining").innerHTML = fmt(j.remaining);
  $("paidLayers").textContent = `${j.paid_layers} / ${j.layer_count}`;
  $("nextAmount").innerHTML = j.next_amount ? fmt(j.next_amount) : "-";
  $("progressPaid").style.width = `${(100 * j.paid_layers) / j.layer_count}%`;
  $("progressPrinted").style.width = `${(100 * j.printed_layers) / j.layer_count}%`;

  const links = [];
  if (j.links?.channel) links.push(`Channel <a href="${j.links.channel}" target="_blank" rel="noopener">${short(j.channel_id)}</a>`);
  if (j.links?.open_tx) links.push(`Open + deposit tx <a href="${j.links.open_tx}" target="_blank" rel="noopener">${short(j.open_tx)}</a>`);
  if (j.links?.close_tx) links.push(`Close tx <a href="${j.links.close_tx}" target="_blank" rel="noopener">${short(j.close_tx)}</a>`);
  if (j.state === "closing") links.push(`<span class="spinner"></span>Closing on testnet${j.close_attempts ? ` (attempt ${j.close_attempts + 1})` : ""}...`);
  if (j.state === "closed" && !j.close_tx) links.push("Nothing was paid, so there was nothing to close with.");
  $("links").innerHTML = links.map((l) => `<li>${l}</li>`).join("");

  const w = $("closeStartWarn");
  if (j.close_start_effective_ledger) {
    w.hidden = false;
    w.textContent = j.state === "closed"
      ? `The payer started a unilateral close (effective at ledger ${j.close_start_effective_ledger}); the operator closed first with the latest signature.`
      : `Payer called close_start, effective at ledger ${j.close_start_effective_ledger}. Closing with the latest signature...`;
  } else {
    w.hidden = true;
  }

  if (j.last_error && j.state === "closing") banner(`Close failed, retrying: ${escapeHtml(j.last_error)}`);

  scene.update({
    printed: j.printed_layers,
    printingIndex: j.state === "printing" ? state.printingIndex : 0,
    layerTimeMs: info?.layer_time_ms,
    defect: j.state !== "printing" && j.reason === "client_stop",
  });
}

function setBadge(s, reason) {
  const b = $("stateBadge");
  const labels = { completed: "completed", client_stop: "stopped by client", payment_timeout: "stopped: no payment", payer_close_start: "closed after payer close_start" };
  b.textContent = s === "closed" && reason ? labels[reason] || reason : s;
  b.className = `badge state-${s}`;
}

function escapeHtml(s) {
  return String(s).replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
}

function describe(e) {
  const d = e.data || {};
  switch (e.type) {
    case "job_created": return [`Order created: ${d.model}, ${d.layers} layers, price ${xlm(d.total)}`];
    case "awaiting_signature": return [`Deposit transaction prepared for ${short(d.payer)}; waiting for the wallet signature`];
    case "channel_opening": return [`Opening payment channel, deposit ${xlm(d.deposit)}${d.payer ? " from the payer's wallet" : ""}...`];
    case "channel_opened": return [`Channel open ${short(d.channel_id)}, deposit ${xlm(d.deposit)}`, "good"];
    case "open_failed": return [`Channel open failed: ${d.error}`, "bad"];
    case "payment_accepted": return [`Signed layer ${d.layer}: +${xlm(d.price)}, cumulative ${xlm(d.amount)}`, "good"];
    case "payment_rejected": return [`Payment rejected: ${d.error}`, "bad"];
    case "layer_started": return [`Printing layer ${d.layer}`];
    case "layer_printed": return [`Layer ${d.layer}/${d.of} done`];
    case "layer_aborted": return [`Layer ${d.layer} aborted`, "bad"];
    case "paused": return [`Paused: no signature for layer ${d.waiting_for_layer}. Auto-stop in ${Math.round(d.stop_in_ms / 1000)} s`, "bad"];
    case "resumed": return ["Payment received, resuming", "good"];
    case "recovered": return [`Server restarted; job restored (${d.paid_layers} paid, ${d.printed_layers} printed)`];
    case "close_start_detected": return [`Payer close_start seen at ledger ${d.ledger}; ${d.ledgers_left} ledgers to react`, "bad"];
    case "stopping": return [`Stopping (${d.reason}): operator gets ${xlm(d.paid)}, refund ${xlm(d.refund)}` + (d.signed > d.paid ? `; the aborted layer is not charged (${xlm(d.signed - d.paid)} stays with you)` : "")];
    case "close_failed": return [`Close attempt ${d.attempt} failed: ${d.error}`, "bad"];
    case "closed": return [d.tx ? `Channel closed: operator ${xlm(d.paid)}, payer refund ${xlm(d.refund)}` : `Closed: ${d.note || "no channel"}`, "good"];
    default: return [e.type];
  }
}

function logEvent(e) {
  const [text, cls] = describe(e);
  const li = document.createElement("li");
  if (cls) li.className = cls;
  const t = new Date(e.at);
  li.innerHTML = `<time>${t.toLocaleTimeString()}</time>${escapeHtml(text)}`;
  $("events").prepend(li);
}

// ---------- flow ----------
async function refresh() {
  if (!state.job) return;
  try {
    state.job = await api("GET", `/jobs/${state.job.id}`);
  } catch (e) {
    banner(`Could not load the job: ${escapeHtml(e.message)}`);
    return;
  }
  render();
  maybePay();
}

let refreshTimer = null;
function scheduleRefresh() {
  clearTimeout(refreshTimer);
  refreshTimer = setTimeout(refresh, 60);
}

function subscribe(jobId) {
  if (state.events) state.events.close();
  $("events").innerHTML = "";
  const es = new EventSource(`/jobs/${jobId}/events`);
  state.events = es;
  es.onopen = () => { $("live").textContent = "live"; $("live").className = "live on"; };
  es.onerror = () => { $("live").textContent = "reconnecting..."; $("live").className = "live"; };
  es.onmessage = () => {};
  const types = ["job_created", "awaiting_signature", "channel_opening", "channel_opened", "open_failed", "payment_accepted", "payment_rejected", "layer_started",
    "layer_printed", "layer_aborted", "paused", "resumed", "recovered", "close_start_detected", "stopping", "close_failed", "closed"];
  for (const t of types) {
    es.addEventListener(t, (m) => {
      const e = JSON.parse(m.data);
      logEvent(e);
      if (t === "layer_started") state.printingIndex = e.data.layer;
      if (t === "layer_printed" || t === "layer_aborted") state.printingIndex = 0;
      if (t === "closed") { es.close(); $("live").textContent = "finished"; $("live").className = "live"; }
      scheduleRefresh();
    });
  }
}

/** Signs the next layer if auto-pay is on and the printer is waiting for it. */
async function maybePay() {
  const j = state.job;
  if (!j || state.paying || !$("autopay").checked || !state.key) return;
  if (!ACTIVE.includes(j.state) || j.paid_layers >= j.layer_count) return;
  if (j.paid_layers !== j.printed_layers) return; // pay only when the printer is ready for the next layer
  await payNext();
}

async function payNext() {
  const j = state.job;
  state.paying = true;
  try {
    // Never trust the server for the amount: sign exactly the cumulative
    // price of the next layer from the quote taken at order time.
    const layer = state.quote?.[j.paid_layers];
    if (!layer) throw new Error("No quote for the next layer");
    const amount = layer.cumulative;
    if (amount !== j.next_amount) throw new Error(`Server asks for ${j.next_amount} stroops, quote says ${amount}. Not signing.`);
    if (amount > j.deposit || amount <= state.lastSigned) throw new Error("Refusing to sign a non-increasing amount or more than the deposit.");
    const signature = await signCommitment(state.key.privateKey, state.netId, j.channel_id, amount);
    const r = await api("POST", `/jobs/${j.id}/pay`, { amount, signature });
    state.lastSigned = amount;
    state.job = r.job;
    banner(null);
  } catch (e) {
    if (e instanceof ApiError && e.body?.job) state.job = e.body.job;
    banner(`Payment failed: ${escapeHtml(e.message)}`);
  } finally {
    state.paying = false;
    render();
  }
}

async function start() {
  const model = $("model").value;
  state.busy = true;
  banner(null);
  render();
  try {
    const job = await api("POST", "/jobs", { model });
    state.job = job;
    state.quote = job.layers.map((l) => ({ index: l.index, cumulative: l.cumulative }));
    state.jobPayer = payerMode() === "wallet" ? state.wallet : null;
    localStorage.setItem(CURRENT_KEY, JSON.stringify({ id: job.id, quote: state.quote, payer: state.jobPayer }));
    scene.setLayers(job.layers);
    subscribe(job.id);
    state.key = await createKey(job.id);
    render();
    if (state.jobPayer) {
      await openFromWallet();
    } else {
      banner('<span class="spinner"></span>Deploying the payment channel on Stellar testnet and depositing the full price. This usually takes 10-30 s...', "info");
      state.job = await api("POST", `/jobs/${job.id}/channel`, { commitment_key: state.key.publicHex });
      banner(null);
    }
  } catch (e) {
    const retry = state.job && state.job.state !== "closed";
    banner(`Could not start: ${escapeHtml(e.message)}${retry ? ' <button id="retryOpen">Retry opening the channel</button>' : ""}`);
    $("retryOpen")?.addEventListener("click", retryOpen);
  } finally {
    state.busy = false;
    await refresh();
  }
}

/**
 * Wallet open: the server builds the channel deploy transaction with the
 * payer's account as source, the wallet signs it, the server checks it is
 * the same transaction and submits it.
 */
async function openFromWallet() {
  const j = state.job;
  if (state.wallet !== state.jobPayer) throw new Error(`Connect the wallet ${short(state.jobPayer)} that pays for this order.`);
  banner('<span class="spinner"></span>Preparing the deposit transaction...', "info");
  state.job = await api("POST", `/jobs/${j.id}/channel`, { commitment_key: state.key.publicHex, payer: state.jobPayer });
  const tx = state.job.wallet_tx;
  if (!tx) throw new Error(`Server returned no transaction to sign (state ${state.job.state}).`);
  render();
  banner(`<span class="spinner"></span>Approve the deposit of ${xlm(state.job.deposit)} in your wallet. It deploys channel ${short(tx.channel_id)} with ${short(state.info.recipient)} as the recipient.`, "info");
  const signed = await signInWallet(tx, state.jobPayer);
  banner('<span class="spinner"></span>Submitting the signed deposit to Stellar testnet. This usually takes 10-30 s...', "info");
  state.job = await api("POST", `/jobs/${j.id}/channel/submit`, { signed_tx: signed });
  banner(null);
}

async function retryOpen() {
  if (state.jobPayer) {
    state.busy = true;
    render();
    try {
      await openFromWallet();
    } catch (e) {
      banner(`Deposit not made: ${escapeHtml(e.message)} <button id="retryOpen">Sign the deposit again</button>`);
      $("retryOpen")?.addEventListener("click", retryOpen);
    } finally {
      state.busy = false;
      await refresh();
    }
    return;
  }
  state.busy = true;
  banner('<span class="spinner"></span>Retrying channel open on testnet...', "info");
  try {
    state.job = await api("POST", `/jobs/${state.job.id}/channel`, { commitment_key: state.key.publicHex });
    banner(null);
  } catch (e) {
    banner(`Channel open failed again: ${escapeHtml(e.message)} <button id="retryOpen">Retry</button>`);
    $("retryOpen")?.addEventListener("click", retryOpen);
  } finally {
    state.busy = false;
    await refresh();
  }
}

async function stop() {
  state.busy = true;
  render();
  try {
    state.job = await api("POST", `/jobs/${state.job.id}/stop`);
  } catch (e) {
    banner(`Stop failed: ${escapeHtml(e.message)}`);
  } finally {
    state.busy = false;
    render();
  }
}

async function payerCloseStart() {
  state.busy = true;
  render();
  try {
    let r;
    if (state.jobPayer) {
      banner('<span class="spinner"></span>Approve close_start in your wallet...', "info");
      const tx = await api("POST", `/jobs/${state.job.id}/payer-tx`, { function: "close_start" });
      const signed = await signInWallet(tx, state.jobPayer);
      banner('<span class="spinner"></span>Submitting close_start to testnet...', "info");
      r = await api("POST", `/jobs/${state.job.id}/payer-tx/submit`, { signed_tx: signed });
    } else {
      banner('<span class="spinner"></span>Demo payer is calling close_start on testnet...', "info");
      r = await api("POST", `/demo/jobs/${state.job.id}/payer-close-start`);
    }
    banner(`Payer close_start submitted: <a target="_blank" rel="noopener" href="${state.info.explorer}/tx/${r.tx}">${short(r.tx)}</a>. Waiting for the operator's watcher...`, "info");
  } catch (e) {
    banner(`close_start failed: ${escapeHtml(e.message)}`);
  } finally {
    state.busy = false;
    render();
  }
}

async function connect() {
  state.busy = true;
  render();
  try {
    state.wallet = await connectWallet(state.info.network_passphrase);
    banner(null);
  } catch (e) {
    state.wallet = null;
    banner(`Wallet: ${escapeHtml(e.message)}`);
  } finally {
    state.busy = false;
    render();
  }
}

async function fund() {
  state.busy = true;
  render();
  banner('<span class="spinner"></span>Asking friendbot to fund your testnet account...', "info");
  try {
    await api("POST", "/testnet/fund", { address: state.wallet });
    banner("Testnet account funded (friendbot gives 10,000 test XLM to new accounts).", "info");
  } catch (e) {
    banner(`Funding failed: ${escapeHtml(e.message)}`);
  } finally {
    state.busy = false;
    render();
  }
}

function newOrder() {
  if (state.events) state.events.close();
  localStorage.removeItem(CURRENT_KEY);
  Object.assign(state, { job: null, quote: null, key: null, jobPayer: null, lastSigned: 0, printingIndex: 0 });
  $("events").innerHTML = "";
  $("live").textContent = "offline";
  banner(null);
  showQuote();
  render();
}

/** Model picker: one card per model, backed by the hidden #model select. */
function buildModelCards() {
  const box = $("modelCards");
  box.innerHTML = "";
  for (const opt of $("model").options) {
    const q = state.models[opt.value];
    if (!q) continue;
    const b = document.createElement("button");
    b.type = "button";
    b.className = "choice";
    b.dataset.model = opt.value;
    b.setAttribute("role", "radio");
    b.innerHTML = `<b>${escapeHtml(opt.textContent)}</b><small>${q.layers.length} layers</small><span class="price">${xlm(q.deposit)}</span>`;
    b.addEventListener("click", () => {
      $("model").value = opt.value;
      $("model").dispatchEvent(new Event("change"));
    });
    box.append(b);
  }
}

function showQuote() {
  const q = state.models[$("model").value];
  if (!q) return;
  if (!state.job) scene.setLayers(q.layers);
  const first = q.layers[0].price;
  $("quote").innerHTML = `First layer <b>${xlm(first)}</b>. The full price <b>${xlm(q.deposit)}</b> is deposited; whatever is not printed comes back when you stop.`;
  render();
}

async function resume() {
  // #watch=<job id>: read-only view of any job (no key, never pays).
  const watch = new URLSearchParams(location.hash.slice(1)).get("watch");
  if (watch) {
    try {
      state.watchOnly = true;
      state.job = await api("GET", `/jobs/${encodeURIComponent(watch)}`);
      $("model").value = state.job.model;
      $("autopay").checked = false;
      $("autopay").disabled = true;
      showQuote();
      scene.setLayers(state.job.layers);
      subscribe(state.job.id);
      banner(`Watching job ${escapeHtml(state.job.id)} (read-only).`, "info");
    } catch (e) {
      banner(`Cannot watch job: ${escapeHtml(e.message)}`);
    }
    return;
  }
  const saved = JSON.parse(localStorage.getItem(CURRENT_KEY) || "null");
  if (!saved) return;
  try {
    const job = await api("GET", `/jobs/${saved.id}`);
    state.job = job;
    state.quote = saved.quote;
    state.key = await loadKey(job.id);
    state.jobPayer = saved.payer || null;
    state.lastSigned = job.paid;
    if (state.jobPayer) {
      document.querySelector('input[name="payer"][value="wallet"]').checked = true;
      if (job.state === "awaiting_signature") {
        banner(`This order waits for the deposit from ${short(state.jobPayer)}. <button id="retryOpen">Connect and sign the deposit</button>`, "info");
        $("retryOpen")?.addEventListener("click", async () => { await connect(); if (state.wallet) retryOpen(); });
      }
    }
    $("model").value = job.model;
    showQuote();
    scene.setLayers(job.layers);
    subscribe(job.id);
    if (!state.key && ACTIVE.includes(job.state)) banner("The signing key for this order is not in this browser, so it cannot pay. Stop the order or start a new one.");
    render();
    maybePay();
  } catch {
    localStorage.removeItem(CURRENT_KEY);
  }
}

window.addEventListener("error", (e) => banner(`Unexpected error: ${escapeHtml(e.message)}`));
window.addEventListener("unhandledrejection", (e) => banner(`Unexpected error: ${escapeHtml(e.reason?.message || e.reason)}`));

window.addEventListener("hashchange", () => location.reload());

async function init() {
  $("startBtn").addEventListener("click", start);
  $("stopBtn").addEventListener("click", stop);
  $("newBtn").addEventListener("click", newOrder);
  $("closeStartBtn").addEventListener("click", payerCloseStart);
  $("connectBtn").addEventListener("click", connect);
  $("fundBtn").addEventListener("click", fund);
  for (const r of document.querySelectorAll('input[name="payer"]')) r.addEventListener("change", render);
  $("model").addEventListener("change", showQuote);
  $("autopay").addEventListener("change", () => { render(); maybePay(); });

  if (!window.isSecureContext || !(await ed25519Supported())) {
    banner("This browser does not support WebCrypto Ed25519 (needs Chrome 137+, Firefox 129+ or Safari 17+, over http://localhost or https). The commitment key must be generated in the browser.");
    return;
  }
  state.netId = await networkId();
  const ok = await selfTest();
  $("selftest").textContent = ok ? "commitment encoder: matches on-chain test vector" : "commitment encoder: MISMATCH";
  if (!ok) { banner("Commitment encoder self-test failed; refusing to sign."); return; }

  try {
    const h = await api("GET", "/health");
    state.info = h.info;
    $("operator").textContent = h.info.recipient || "-";
    const m = await api("GET", "/models");
    for (const q of m.models) state.models[q.model] = q;
    buildModelCards();
  } catch (e) {
    banner(`Server not available: ${escapeHtml(e.message)}`);
    return;
  }
  showQuote();
  await resume();
  render();
}

init().catch((e) => banner(`Startup failed: ${escapeHtml(e.stack || e.message)}`));
