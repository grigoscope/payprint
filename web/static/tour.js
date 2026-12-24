// First-visit guided tour: dims the page, highlights one part at a time and
// explains it. Shown once (remembered in localStorage); the "Tour" button in
// the header replays it. No dependencies.

const SEEN_KEY = "payprint.tourSeen.v1";

const STEPS = [
  {
    title: "Welcome to PayPrint",
    text: "Pay a 3D printer layer by layer on the Stellar testnet. You only pay for what is printed, and you can stop at any time. A quick tour: about 30 seconds.",
  },
  {
    target: "#modelCards",
    title: "1. Pick what to print",
    text: "A built-in model or your own sliced G-code. Each layer has its own price: thick solid layers cost more than thin walls.",
  },
  {
    target: "#payerBox",
    title: "Who pays the deposit",
    text: "Demo account needs nothing installed: the server plays the buyer with test XLM. Or connect your own Varial / Freighter wallet on Testnet.",
  },
  {
    target: "#startBtn",
    title: "2. Deposit and start",
    text: "The full price goes into a one-way payment channel on-chain. The operator cannot take it yet: they get only what you sign for.",
  },
  {
    target: ".viewer",
    title: "Watch it print",
    text: "Before each layer your browser signs a payment for the layers so far. The printer prints only paid layers. Gold: printed and paid. Wireframe: not paid yet.",
  },
  {
    target: ".switch",
    title: "You decide when to pay",
    text: "Signing is automatic. Turn this off and payments stop: the printer pauses, then stops and settles.",
  },
  {
    target: "#paymentCard",
    title: "3. Stop any time, get the rest back",
    text: "Spot a defect? Press Stop. The operator gets paid for the printed layers, the rest comes back to you in the same on-chain transaction.",
  },
  {
    target: ".log",
    title: "Everything that happens",
    text: "Every signature, layer and transaction shows up here live, with links to the testnet explorer under On-chain details.",
  },
  {
    title: "Ready",
    text: "Testnet only: test XLM, no real money. Press Deposit and start printing to try it. You can replay this tour from the Tour button at the top.",
    last: true,
  },
];

const PAD = 8;
let root, hole, card, i = 0, prevFocus = null;

function el(tag, cls, html) {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  if (html !== undefined) e.innerHTML = html;
  return e;
}

function build() {
  root = el("div", "tour");
  root.setAttribute("role", "dialog");
  root.setAttribute("aria-modal", "true");
  root.setAttribute("aria-labelledby", "tourTitle");
  hole = el("div", "tour-hole");
  card = el("div", "tour-card");
  card.innerHTML = `
    <div class="tour-step" id="tourStep"></div>
    <h3 id="tourTitle"></h3>
    <p id="tourText"></p>
    <div class="tour-foot">
      <div class="tour-dots" aria-hidden="true">${STEPS.map(() => "<i></i>").join("")}</div>
      <div class="tour-btns">
        <button type="button" class="tour-skip">Skip</button>
        <button type="button" class="tour-back">Back</button>
        <button type="button" class="tour-next primary">Next</button>
      </div>
    </div>`;
  root.append(hole, card);
  // A click on the dimmed area does nothing: only the buttons move the tour,
  // so a stray click cannot start a paid order.
  root.addEventListener("click", (e) => e.stopPropagation());
  card.querySelector(".tour-skip").onclick = () => end();
  card.querySelector(".tour-back").onclick = () => go(i - 1);
  card.querySelector(".tour-next").onclick = () => (STEPS[i].last ? end() : go(i + 1));
  document.body.append(root);
}

function visible(t) {
  if (!t) return false;
  const r = t.getBoundingClientRect();
  return r.width > 0 && r.height > 0 && !t.closest("[hidden]");
}

function go(n) {
  i = Math.max(0, Math.min(STEPS.length - 1, n));
  const s = STEPS[i];
  let t = s.target ? document.querySelector(s.target) : null;
  if (!visible(t)) t = null;
  card.querySelector("#tourStep").textContent = `${i + 1} of ${STEPS.length}`;
  card.querySelector("#tourTitle").textContent = s.title;
  card.querySelector("#tourText").textContent = s.text;
  card.querySelector(".tour-back").hidden = i === 0;
  card.querySelector(".tour-skip").hidden = !!s.last;
  card.querySelector(".tour-next").textContent = s.last ? "Got it" : i === 0 ? "Show me" : "Next";
  card.querySelectorAll(".tour-dots i").forEach((d, k) => d.classList.toggle("on", k === i));
  root.classList.toggle("centered", !t);
  root._target = t;
  if (t) {
    t.scrollIntoView({ block: "center", behavior: matchMedia("(prefers-reduced-motion: reduce)").matches ? "auto" : "smooth" });
    // A newer scroll (fast clicks, a key held down) can cancel the smooth
    // one: if the target is still off screen, jump to it.
    clearTimeout(root._fix);
    root._fix = setTimeout(() => {
      if (root?._target !== t) return;
      const r = t.getBoundingClientRect();
      if (r.bottom < 40 || r.top > innerHeight - 40) t.scrollIntoView({ block: "center" });
    }, 600);
  }
  card.querySelector(".tour-next").focus({ preventScroll: true });
}

function place() {
  if (!root) return;
  const t = root._target;
  const vw = innerWidth, vh = innerHeight;
  const cw = Math.min(360, vw - 24);
  card.style.width = cw + "px";
  if (!t) {
    hole.style.cssText = `left:${vw / 2}px;top:${vh / 2}px;width:0;height:0`;
    card.style.left = (vw - cw) / 2 + "px";
    card.style.top = Math.max(12, (vh - card.offsetHeight) / 2) + "px";
    return;
  }
  const r = t.getBoundingClientRect();
  const x = Math.max(4, r.left - PAD), y = Math.max(4, r.top - PAD);
  const w = Math.min(vw - 8, r.right + PAD) - x, h = Math.min(vh - 8, r.bottom + PAD) - y;
  hole.style.cssText = `left:${x}px;top:${y}px;width:${w}px;height:${h}px`;
  const ch = card.offsetHeight, gap = 14;
  let top;
  if (y + h + gap + ch <= vh - 12) top = y + h + gap; // below
  else if (y - gap - ch >= 12) top = y - gap - ch; // above
  else top = vh - ch - 12; // over the bottom of a tall target
  let left = r.left + r.width / 2 - cw / 2;
  left = Math.max(12, Math.min(vw - cw - 12, left));
  card.style.left = left + "px";
  card.style.top = Math.max(12, top) + "px";
}

function onKey(e) {
  if (!root) return;
  if (e.key === "Escape") end();
  else if (e.key === "ArrowRight") STEPS[i].last ? end() : go(i + 1);
  else if (e.key === "ArrowLeft") go(i - 1);
  else if (e.key === "Tab") {
    // Keep focus inside the tour card.
    const b = [...card.querySelectorAll("button:not([hidden])")];
    const k = b.indexOf(document.activeElement);
    e.preventDefault();
    b[(k + (e.shiftKey ? -1 : 1) + b.length) % b.length].focus();
  } else return;
  e.preventDefault();
}

export function startTour() {
  if (root) return;
  prevFocus = document.activeElement;
  build();
  addEventListener("resize", place);
  addEventListener("scroll", place, true);
  addEventListener("keydown", onKey, true);
  requestAnimationFrame(() => root.classList.add("show"));
  go(0);
  // The highlight follows its target every frame: smooth scrolling, layout
  // changes and late-loading content all move it.
  const follow = () => { if (!root) return; place(); requestAnimationFrame(follow); };
  requestAnimationFrame(follow);
}

function end() {
  localStorage.setItem(SEEN_KEY, "1");
  removeEventListener("resize", place);
  removeEventListener("scroll", place, true);
  removeEventListener("keydown", onKey, true);
  root.remove();
  root = null;
  scrollTo({ top: 0 });
  prevFocus?.focus?.({ preventScroll: true });
}

// First visit only, and not over an order already in progress.
export function maybeStartTour({ busy }) {
  if (busy || localStorage.getItem(SEEN_KEY)) return;
  startTour();
}
