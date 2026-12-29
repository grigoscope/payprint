// PayPrint browser client. Vanilla JS, no build step.
import { FlatScene } from "./flatscene.js";
import { networkId, signCommitment, selfTest, ed25519Supported } from "./commitment.js";
import { createKey, loadKey } from "./keystore.js";
import { connectWallet, signInWallet } from "./wallet.js";
import { startTour, maybeStartTour } from "./tour.js";

const $ = (id) => document.getElementById(id);
const ACTIVE = ["ready", "printing", "paused"];
const STOPPABLE = [...ACTIVE, "awaiting_signature"];
const CURRENT_KEY = "payprint.currentJob";

const state = {
  info: null,
  models: {},       // model -> quote {layers, deposit}; "gcode": the uploaded file {layers, deposit, file, draft, preview}
  job: null,
  quote: null,      // layers as priced when the job was created; the client signs only these amounts
  key: null,        // { privateKey, publicHex }
  netId: null,
  paying: false,
  lastSigned: 0,
  printingIndex: 0,
  defectLayer: 0,    // layer with a simulated defect (view only), 0: none
  events: null,
  busy: false,
  wallet: null,     // connected wallet account (G...), if any
  jobPayer: null,   // wallet account that funds the current job; null: demo payer
};

const payerMode = () => document.querySelector('input[name="payer"]:checked')?.value || "demo";

// Three.js view; falls back to an isometric 2D view if WebGL is unavailable
// (or with ?view=2d in the URL).
let scene;
try {
  if (new URLSearchParams(location.search).get("view") === "2d") throw new Error("2D view requested");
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
const calm = matchMedia("(prefers-reduced-motion: reduce)");

// Amounts count up to the new value; the final text is the exact xlm() string.
function countTo(el, stroops, extra = "") {
  const to = stroops === undefined || stroops === null ? null : Number(stroops);
  const from = el.dataset.v === undefined ? null : Number(el.dataset.v);
  el.dataset.v = to ?? "";
  cancelAnimationFrame(el._raf);
  const done = () => { el.innerHTML = xlm(stroops) + extra; };
  if (to === null || from === null || from === to || calm.matches) return done();
  const t0 = performance.now(), ms = 450;
  const step = (t) => {
    const k = Math.min(1, (t - t0) / ms), e = 1 - (1 - k) ** 3;
    if (k >= 1) return done();
    el.innerHTML = `${((from + (to - from) * e) / 1e7).toFixed(4)} XLM` + extra;
    el._raf = requestAnimationFrame(step);
  };
  el._raf = requestAnimationFrame(step);
}

// The layer counter pops when a layer finishes.
function setCount(n) {
  const el = $("layerNow");
  if (el.textContent === String(n)) return;
  const grew = Number(el.textContent) < n;
  el.textContent = n;
  if (grew && !calm.matches) { el.classList.remove("pop"); void el.offsetWidth; el.classList.add("pop"); }
}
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
  const needsFile = !j && $("model").value === "gcode" && !state.models.gcode;
  $("startBtn").disabled = busy || !info || !!(j && j.state !== "closed") || state.watchOnly || (walletMode && !state.wallet) || needsFile;
  $("startBtn").hidden = !!j;
  $("startBtn").textContent = walletMode && !state.wallet ? "Connect a wallet to start"
    : info?.operator ? "Send to the printer operator"
    : walletMode ? "Sign deposit in wallet and start" : "Deposit and start printing";
  $("newBtn").hidden = !(j && j.state === "closed") || state.watchOnly;
  $("stopBtn").hidden = !j || !STOPPABLE.includes(j.state);
  $("defectBtn").hidden = !j || j.state !== "printing" || state.watchOnly || !!state.defectLayer;
  $("stopBtn").classList.toggle("attn", !!state.defectLayer && !!j && STOPPABLE.includes(j.state));
  $("defectNote").hidden = !state.defectLayer || !j || !STOPPABLE.includes(j.state);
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
    ? `Connected <code title="${state.wallet}">${short(state.wallet)}</code>`
    : "Install Varial (formerly Freighter), switch it to Testnet, then connect.";
  // close_start: from the wallet that funded the job, or the demo payer.
  const canCloseStart = state.jobPayer ? state.wallet === state.jobPayer : !!info?.demo;
  $("closeStartBtn").disabled = busy || !j || !ACTIVE.includes(j.state) || state.watchOnly || !canCloseStart;
  $("demoBox").hidden = !(info && (info.demo || state.jobPayer));
  $("closeStartBtn").textContent = state.jobPayer ? "Sign close_start in my wallet" : "Payer calls close_start";

  if (!j) {
    const q = state.models[$("model").value];
    $("layerNow").textContent = 0;
    $("layerTotal").textContent = q ? q.layers.length : 0;
    setBadge("idle");
    for (const id of ["deposit", "paid", "charged", "remaining", "paidLayers", "nextAmount"]) $(id).textContent = "-";
    delete $("charged").dataset.v; delete $("remaining").dataset.v;
    $("amounts").hidden = $("progress").hidden = true;
    $("paymentEmpty").hidden = false;
    $("links").innerHTML = "";
    $("statusLine").textContent = "";
    $("progressPaid").style.width = $("progressPrinted").style.width = "0";
    $("closeStartWarn").hidden = true;
    $("chargeNote").hidden = true;
    return;
  }
  setCount(j.printed_layers);
  $("layerTotal").textContent = j.layer_count;
  $("amounts").hidden = $("progress").hidden = false;
  $("paymentEmpty").hidden = true;
  setBadge(j.state, j.reason);
  $("deposit").innerHTML = fmt(j.deposit);
  $("paid").innerHTML = fmt(j.paid);
  // A stop during layer 1 has no earlier payment to settle on, so layer 1 is charged.
  const minCharge = j.printed_layers === 0 && j.charged > 0 && (j.state === "closing" || j.state === "closed");
  countTo($("charged"), j.charged ?? j.paid,
    minCharge ? "<small>layer 1 is the minimum charge</small>"
    : j.charged < j.paid ? "<small>unfinished layer not charged</small>" : "");
  $("chargeNote").hidden = !minCharge;
  countTo($("remaining"), j.remaining);
  $("statusLine").innerHTML = statusLine(j);
  $("paidLayers").textContent = `${j.paid_layers} / ${j.layer_count}`;
  $("nextAmount").innerHTML = j.next_amount ? fmt(j.next_amount) : "-";
  $("progressPaid").style.width = `${(100 * j.paid_layers) / j.layer_count}%`;
  $("progressPrinted").style.width = `${(100 * j.printed_layers) / j.layer_count}%`;

  const links = [];
  // A second link per transaction (raw Horizon JSON), in case the explorer is down.
  const raw = (h) => (state.info?.tx_json && h ? ` <a class="raw" href="${state.info.tx_json}/${h}" target="_blank" rel="noopener" title="The same transaction as JSON from Horizon">(JSON)</a>` : "");
  if (j.links?.channel) links.push(`Channel <a href="${j.links.channel}" target="_blank" rel="noopener">${short(j.channel_id)}</a>`);
  if (j.links?.open_tx) links.push(`Open + deposit tx <a href="${j.links.open_tx}" target="_blank" rel="noopener">${short(j.open_tx)}</a>${raw(j.open_tx)}`);
  if (j.links?.close_tx) links.push(`Close tx <a href="${j.links.close_tx}" target="_blank" rel="noopener">${short(j.close_tx)}</a>${raw(j.close_tx)}`);
  $("links").innerHTML = links.map((l) => `<li>${l}</li>`).join("");

  const w = $("closeStartWarn");
  if (j.close_start_effective_ledger) {
    w.hidden = false;
    w.textContent = j.state === "closed"
      ? "The payer tried to close the channel alone. The operator closed first with the latest payment."
      : "The payer is trying to close the channel alone. Closing now with the latest payment...";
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

const STATE_LABELS = { new: "waiting for operator", idle: "ready", awaiting_signature: "waiting for wallet", ready: "starting", printing: "printing", paused: "paused", closing: "settling", closed: "done" };
const REASON_LABELS = { completed: "completed", client_stop: "stopped by you", payment_timeout: "stopped: no payment", payer_close_start: "closed by operator", operator_declined: "declined by operator" };

function setBadge(s, reason) {
  const b = $("stateBadge");
  b.textContent = s === "closed" && reason ? REASON_LABELS[reason] || reason : STATE_LABELS[s] || s;
  b.className = `badge state-${s}`;
}

/** One plain sentence under the progress bar. */
function statusLine(j) {
  switch (j.state) {
    case "new":
      if (j.operator === "pending") return '<span class="spinner"></span>Waiting for the printer operator to accept your order. Nothing is deposited yet.';
      if (j.operator === "accepted") return '<span class="spinner"></span>Accepted by the operator. Depositing...';
      return "";
    case "awaiting_signature": return "Approve the deposit in your wallet to start.";
    case "ready": return '<span class="spinner"></span>Starting the printer...';
    case "printing": return `Layer ${state.printingIndex || j.printed_layers + 1} of ${j.layer_count} is printing.`;
    case "paused": return "Waiting for your payment. The printer stops if none comes.";
    case "closing": return '<span class="spinner"></span>Settling on Stellar testnet...';
    case "closed":
      if (j.reason === "operator_declined") return "The printer operator declined this order. Nothing was deposited.";
      return (j.close_tx ? `Done. Settled on-chain: you got <b>${xlm(j.remaining)}</b> back.` : "Done. Nothing was paid, so nothing had to be settled.")
        + (j.part_ready ? " The operator has taken your part off the printer." : "");
    default: return "";
  }
}

function escapeHtml(s) {
  return String(s).replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
}

// [text, class, minor]: minor events are hidden unless "all events" is on.
function describe(e) {
  const d = e.data || {};
  switch (e.type) {
    case "job_created": return [`Order: ${d.file || d.model}, ${d.layers} layers, ${xlm(d.total)}`, "", true];
    case "printer_stopped": return ["Printer stopped: nozzle lifted, heaters off"];
    case "operator_accepted": return ["The printer operator accepted your order", "good"];
    case "operator_declined": return ["The printer operator declined your order", "bad"];
    case "part_ready": return [`The operator took the part off the printer (${d.printed_layers} of ${d.of} layers)`, "good"];
    case "awaiting_signature": return ["Waiting for the deposit signature in your wallet"];
    case "channel_opening": return [`Depositing ${xlm(d.deposit)}...`];
    case "channel_opened": return [`Deposit of ${xlm(d.deposit)} locked in the channel`, "good"];
    case "open_failed": return [`Deposit failed: ${d.error}`, "bad"];
    case "payment_accepted": return [`Paid for layer ${d.layer}: ${xlm(d.price)}`, "", true];
    case "payment_rejected": return [`Payment rejected: ${d.error}`, "bad"];
    case "layer_started": return [`Printing layer ${d.layer}`, "", true];
    case "layer_printed": return [`Layer ${d.layer} of ${d.of} printed`];
    case "layer_aborted": return [`Layer ${d.layer} stopped halfway`, "bad"];
    case "paused": return [`Paused: waiting for payment for layer ${d.waiting_for_layer}`, "bad"];
    case "resumed": return ["Payment received, printing again", "good"];
    case "recovered": return ["Server restarted; your order was restored"];
    case "close_start_detected": return ["The payer tried to close the channel alone", "bad"];
    case "stopping": return [`Stopping: operator gets ${xlm(d.paid)}, you get ${xlm(d.refund)} back` + (d.printed_layers === 0 && d.paid > 0 ? " (stopped during layer 1: layer 1 is the minimum charge)"
      : d.signed > d.paid ? " (the unfinished layer is not charged)" : "")];
    case "defect_simulated": return [`Defect on layer ${d.layer} (simulated): filament spaghetti`, "bad"];
    case "close_failed": return [`Settlement attempt ${d.attempt} failed, retrying`, "bad"];
    case "closed": return [d.tx ? `Settled on-chain: operator ${xlm(d.paid)}, back to you ${xlm(d.refund)}` : "Done, nothing to settle", "good"];
    default: return [e.type, "", true];
  }
}

function logEvent(e) {
  const [text, cls, minor] = describe(e);
  const li = document.createElement("li");
  li.className = [cls, minor && "minor"].filter(Boolean).join(" ");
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
  es.onopen = () => { $("live").hidden = false; $("live").textContent = "live"; $("live").className = "live on"; };
  es.onerror = () => { $("live").hidden = false; $("live").textContent = "reconnecting..."; $("live").className = "live"; };
  es.onmessage = () => {};
  const types = ["job_created", "operator_accepted", "operator_declined", "part_ready", "awaiting_signature", "channel_opening", "channel_opened", "open_failed", "payment_accepted", "payment_rejected", "layer_started",
    "layer_printed", "layer_aborted", "paused", "resumed", "recovered", "close_start_detected", "stopping", "close_failed", "closed"];
  for (const t of types) {
    es.addEventListener(t, (m) => {
      const e = JSON.parse(m.data);
      logEvent(e);
      if (t === "layer_started") state.printingIndex = e.data.layer;
      if (t === "layer_printed" || t === "layer_aborted") state.printingIndex = 0;
      // With a printer operator, keep listening until they take the part off.
      const last = t === "part_ready" || (t === "closed" && !state.info?.operator) || (t === "closed" && e.data.reason === "operator_declined");
      if (last) { es.close(); $("live").textContent = "finished"; $("live").className = "live"; }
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
    // An uploaded file is already a job (priced, not opened yet).
    const job = model === "gcode" ? await api("GET", `/jobs/${state.models.gcode.draft}`) : await api("POST", "/jobs", { model });
    if (job.state !== "new") throw new Error("this upload was already used for an order; upload the file again");
    state.job = job;
    state.quote = job.layers.map((l) => ({ index: l.index, cumulative: l.cumulative }));
    state.jobPayer = payerMode() === "wallet" ? state.wallet : null;
    localStorage.setItem(CURRENT_KEY, JSON.stringify({ id: job.id, quote: state.quote, payer: state.jobPayer }));
    scene.setLayers(job.layers, state.models.gcode?.draft === job.id ? state.models.gcode.preview : null);
    subscribe(job.id);
    state.key = await createKey(job.id);
    render();
    if (job.operator === "pending") await waitForOperator(job.id);
    if (state.jobPayer) {
      await openFromWallet();
    } else {
      banner('<span class="spinner"></span>Depositing the price on Stellar testnet. About 10-30 s...', "info");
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

/** Waits until the printer operator accepts (or declines) the order. */
async function waitForOperator(id) {
  banner('<span class="spinner"></span>Order sent. Waiting for the printer operator to accept it; nothing is deposited until then.', "info");
  for (;;) {
    const j = await api("GET", `/jobs/${id}`);
    state.job = j;
    render();
    if (j.operator === "accepted") { banner(null); return; }
    if (j.operator !== "pending" || j.state !== "new") throw new Error("the printer operator declined this order. Nothing was deposited.");
    await new Promise((r) => setTimeout(r, 2000));
  }
}

/** Shows whether the operator's printer is connected (printer agent). */
async function watchAgent() {
  const tag = $("agentTag");
  try {
    const a = await api("GET", "/agent");
    tag.textContent = a.online ? `${a.status.printer || "printer"} · online` : "printer offline";
    tag.classList.toggle("off", !a.online);
    tag.title = a.online ? `Real printer run by its operator: ${a.status.state}${a.status.detail ? ", " + a.status.detail : ""}` : "The operator's printer agent is not connected right now";
  } catch { tag.textContent = "printer status unknown"; tag.classList.add("off"); }
  tag.hidden = false;
  setTimeout(watchAgent, 5000);
}

/**
 * Wallet open: the server builds the channel deploy transaction with the
 * payer's account as source, the wallet signs it, the server checks it is
 * the same transaction and submits it.
 */
async function openFromWallet() {
  const j = state.job;
  if (state.wallet !== state.jobPayer) throw new Error(`Connect the wallet ${short(state.jobPayer)} that pays for this order.`);
  banner('<span class="spinner"></span>Preparing the deposit...', "info");
  state.job = await api("POST", `/jobs/${j.id}/channel`, { commitment_key: state.key.publicHex, payer: state.jobPayer });
  const tx = state.job.wallet_tx;
  if (!tx) throw new Error(`Server returned no transaction to sign (state ${state.job.state}).`);
  render();
  banner(`<span class="spinner"></span>Approve the deposit of ${xlm(state.job.deposit)} in your wallet.`, "info");
  const signed = await signInWallet(tx, state.jobPayer);
  banner('<span class="spinner"></span>Sending the deposit to Stellar testnet. About 10-30 s...', "info");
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

/**
 * Demo aid: draws a failed layer ("spaghetti") on the layer in progress, so a
 * visitor sees why they would press Stop. View only: the order, the printer
 * and the payments are not affected.
 */
function simulateDefect() {
  const j = state.job;
  if (!j || j.state !== "printing" || state.defectLayer) return;
  const n = state.printingIndex || Math.min(j.printed_layers + 1, j.layer_count);
  state.defectLayer = n;
  scene.setDefect(n);
  logEvent({ type: "defect_simulated", at: new Date().toISOString(), data: { layer: n } });
  // The long part is hidden on narrow screens, where the note would cover the part.
  $("defectNote").innerHTML = `<b>Layer ${n} failed</b> (simulated)<span class="long">: the filament came loose</span>. Press <b>Stop</b><span class="long">: you pay for the layers printed so far, the layer in progress and the rest come back`
    + (n === 1 ? " (layer 1 is the minimum charge)" : "") + "</span>.";
  render();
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
    banner(`Payer's close_start is on-chain (<a target="_blank" rel="noopener" href="${state.info.explorer}/tx/${r.tx}">tx</a>). The operator should close first in a few seconds...`, "info");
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
    banner("Funded with 10,000 test XLM.", "info");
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
  Object.assign(state, { job: null, quote: null, key: null, jobPayer: null, lastSigned: 0, printingIndex: 0, defectLayer: 0 });
  scene.setDefect(0);
  delete state.models.gcode; // an upload is one order
  $("events").innerHTML = "";
  $("live").hidden = true;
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
    const upload = opt.value === "gcode";
    if (!q && !upload) continue;
    if (!upload && state.info?.gcode_only) continue; // a real printer prints uploaded files only
    const b = document.createElement("button");
    b.type = "button";
    b.className = "choice";
    b.dataset.model = opt.value;
    b.setAttribute("role", "radio");
    if (upload) {
      b.innerHTML = q
        ? `<b title="${escapeHtml(q.file)}">${escapeHtml(q.file)}</b><small>${q.layers.length} layers</small><span class="price">${xlm(q.deposit)}</span>`
        : `<b>Your G-code</b><small>Upload a sliced file</small><span class="price">.gcode</span>`;
    } else {
      b.innerHTML = `<b>${escapeHtml(opt.textContent)}</b><small>${q.layers.length} layers</small><span class="price">${xlm(q.deposit)}</span>`;
    }
    b.addEventListener("click", () => {
      // The file card: a first click selects it (showing the sample link)
      // and opens the file picker; once selected, a click picks another file.
      if (upload && (!q || $("model").value === "gcode")) $("gcodeFile").click();
      if ($("model").value === opt.value) return;
      $("model").value = opt.value;
      $("model").dispatchEvent(new Event("change"));
    });
    box.append(b);
  }
}

/** Uploads a G-code file: the server slices and prices it as a new job. */
async function uploadGCode(name, body) {
  state.busy = true;
  banner(`<span class="spinner"></span>Reading ${escapeHtml(name)}...`, "info");
  render();
  try {
    const resp = await fetch(`/jobs/gcode?name=${encodeURIComponent(name)}`, { method: "POST", headers: { "Content-Type": "text/x-gcode" }, body });
    const data = await resp.json().catch(() => null);
    if (!resp.ok) throw new ApiError(resp.status, data);
    const preview = await api("GET", `/jobs/${data.id}/preview`);
    state.models.gcode = { layers: data.layers, deposit: data.deposit, file: data.file, draft: data.id, preview };
    $("model").value = "gcode";
    buildModelCards();
    banner(null);
    showQuote();
  } catch (e) {
    banner(`Could not use this file: ${escapeHtml(e.message)}`);
  } finally {
    state.busy = false;
    render();
  }
}

async function useSample(ev) {
  ev.preventDefault();
  const resp = await fetch("samples/hex-cup.gcode");
  await uploadGCode("hex-cup.gcode", await resp.blob());
}

async function previewOf(job) {
  if (job.model !== "gcode") return null;
  try { return await api("GET", `/jobs/${job.id}/preview`); } catch { return null; }
}

function showQuote() {
  const model = $("model").value;
  const q = state.models[model];
  $("gcodeHint").hidden = model !== "gcode" && !state.info?.gcode_only;
  if (!q) {
    if (model === "gcode") {
      if (!state.job) scene.setLayers([]);
      $("quote").innerHTML = "Upload a sliced G-code file to get a price per layer.";
    }
    render();
    return;
  }
  if (!state.job) scene.setLayers(q.layers, q.preview);
  const prices = q.layers.map((l) => l.price);
  const lo = prices.reduce((a, b) => (a < b ? a : b)), hi = prices.reduce((a, b) => (a > b ? a : b));
  $("quote").innerHTML = model === "gcode"
    ? `Deposit <b>${xlm(q.deposit)}</b>, <b>${xlm(lo)}</b> to <b>${xlm(hi)}</b> per layer by filament and machine time. Layer 1 is always charged; unprinted layers come back.`
    : `Deposit <b>${xlm(q.deposit)}</b>, from <b>${xlm(prices[0])}</b> per layer. Layer 1 is always charged; unprinted layers come back.`;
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
      scene.setLayers(state.job.layers, await previewOf(state.job));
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
    const preview = await previewOf(job);
    if (preview) {
      state.models.gcode = { layers: job.layers, deposit: job.deposit, file: job.file, draft: job.id, preview };
      buildModelCards();
    }
    showQuote();
    scene.setLayers(job.layers, preview);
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
  $("defectBtn").addEventListener("click", simulateDefect);
  $("newBtn").addEventListener("click", newOrder);
  $("closeStartBtn").addEventListener("click", payerCloseStart);
  $("connectBtn").addEventListener("click", connect);
  $("fundBtn").addEventListener("click", fund);
  for (const r of document.querySelectorAll('input[name="payer"]')) r.addEventListener("change", render);
  $("model").addEventListener("change", showQuote);
  $("gcodeFile").addEventListener("change", (e) => {
    const f = e.target.files[0];
    e.target.value = "";
    if (f) uploadGCode(f.name, f);
  });
  $("sampleLink").addEventListener("click", useSample);
  $("tourBtn").addEventListener("click", startTour);
  $("autopay").addEventListener("change", () => { render(); maybePay(); });
  $("verbose").addEventListener("change", (e) => document.querySelector(".log").classList.toggle("verbose", e.target.checked));

  if (!window.isSecureContext || !(await ed25519Supported())) {
    banner("This browser does not support WebCrypto Ed25519 (needs Chrome 137+, Firefox 129+ or Safari 17+, over http://localhost or https). The commitment key must be generated in the browser.");
    return;
  }
  state.netId = await networkId();
  const ok = await selfTest();
  $("selftest").textContent = ok ? "matches on-chain test vector" : "MISMATCH";
  if (!ok) { banner("Commitment encoder self-test failed; refusing to sign."); return; }

  try {
    const h = await api("GET", "/health");
    state.info = h.info;
    $("operator").textContent = h.info.recipient || "-";
    const m = await api("GET", "/models");
    for (const q of m.models) state.models[q.model] = q;
    if (h.info.gcode_only) $("model").value = "gcode";
    if (h.info.operator) watchAgent();
    buildModelCards();
  } catch (e) {
    banner(`Server not available: ${escapeHtml(e.message)}`);
    return;
  }
  showQuote();
  await resume();
  render();
  maybeStartTour({ busy: !!state.job });
}

init().catch((e) => banner(`Startup failed: ${escapeHtml(e.stack || e.message)}`));
