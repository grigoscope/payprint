# PayPrint

**Remote 3D printing, paid layer by layer over a Stellar payment channel.**
The customer deposits the job price into a one-way payment channel and signs a
tiny off-chain payment before every layer. They can stop the print at any moment
(a defect, a camera shows spaghetti): the printer operator keeps what was signed,
and the rest of the deposit goes back to the customer in the same closing
transaction. A 30-layer job takes **two on-chain transactions** (open, close), not
thirty.

Built for **Stellar Hacks: Full Orbit**. Runs on **Stellar testnet only**.

**Live demo (testnet, nothing to install):** [payprint-production.up.railway.app](https://payprint-production.up.railway.app).
Pick a model, press **Deposit and start printing**, then **Stop** at any layer.
On the first visit a short guided tour highlights each part of the page; the
**Tour** button in the header replays it.

**Demo video (1 min, voiced):** [YouTube](https://youtu.be/FA_Kz3MtxbE) (also in the repo:
[docs/payprint-demo.mp4](docs/payprint-demo.mp4)): order, per-layer
payment, stop on a defect with fair settlement, a cheating payer caught by the
watcher, your own G-code, a real Klipper printer.

![PayPrint UI: a vase paused after 2 of 30 layers because the next layer was not signed; printed layers are solid, unpaid layers are a wireframe; the panel shows what the operator gets and what goes back to the customer](docs/img/vase-3d.png)

## For judges: check it in 3 minutes

| Step | What to do | What you should see |
|---|---|---|
| 1. Live demo | Open [payprint-production.up.railway.app](https://payprint-production.up.railway.app), press **Deposit and start printing**, then **Stop** after a few layers | Layers turn gold as they are paid; after Stop the panel shows what the operator got and what came back, and **On-chain details** links the open and close transactions |
| 2. Without a browser | `go run ./cmd/demo -server https://payprint-production.up.railway.app` | A full order against the live demo with testnet transaction hashes, ending in `DEMO OK` |
| 3. Run it yourself | `docker compose up`, then open http://localhost:8080 | The same app with its own operator account, created on testnet at first start ([How to run](#how-to-run)) |
| 4. Tests | `make test` (unit, `-race`, no network); `make integration` (testnet, 3-5 min) | All pass; what each layer covers is in [Tests and what was verified](#tests-and-what-was-verified) |
| 5. On-chain evidence | [Testnet evidence](#testnet-evidence) | The contract, its wasm hash and the open / close transactions of each scenario, all on testnet |

Where each judging question is answered:

* **Working product:** the steps above; [Rules the server enforces](#rules-the-server-enforces);
  what is simulated or not built: [Limitations and what is mocked](#limitations-and-what-is-mocked).
* **Innovation:** paying physical work per unit of progress over a payment channel,
  [What happens on-chain](#what-happens-on-chain), [Relation to MPP sessions](#relation-to-mpp-sessions).
* **Market fit:** [Who it is for and why](#who-it-is-for-and-why).
* **Code quality:** [Architecture](#architecture), [Tests and what was verified](#tests-and-what-was-verified),
  CI on every PR.
* **Hackathon scope:** [What was built during Stellar Hacks: Full Orbit](#what-was-built-during-stellar-hacks-full-orbit).

## Who it is for and why

The idea comes from Death Stranding, where a chiral network links scattered
outposts and a chiral printer at any of them fabricates what you need, paid for
with the resources you bring. PayPrint is that for real: Stellar is the open
network, a 3D printer is the fabricator, and a payment channel pays for each
printed layer and nothing more.

Remote and on-demand printing (print farms, makerspaces, marketplaces that route
jobs to independent printer owners) has a trust problem in both directions:

* **Customers prepay** for prints that can fail halfway. Disputes and refunds are
  manual.
* **Operators who print first** risk not getting paid for machine time and material.

PayPrint makes the payment follow the work at the finest useful granularity, one
layer:

* The customer pays **only for printed layers**: nothing prints without a valid
  signature for that layer, and if they stop while a signed layer is printing, that
  layer is not charged (the operator closes with the previous signature).
* The operator's risk is **zero for printed layers**: every printed layer is covered
  by a signed cumulative commitment backed by the on-chain deposit, which the
  operator can close on at any time, even if the customer disappears.
* Fees stay flat: per-layer payments are off-chain signatures, only open and close
  hit the ledger.

The same pattern fits other metered physical work, such as CNC or laser-cutting
time or charging: pay per unit of verified progress, and stop at any unit.

### Relation to MPP sessions

Stellar's 2026 agentic-payments work includes MPP (Machine Payments Protocol). Its
session intent on Stellar is built on the same
[`one-way-channel`](https://github.com/stellar-experimental/one-way-channel)
contract that PayPrint uses: the payer deposits once, signs cumulative off-chain
commitments, and the recipient closes with the highest one while the rest goes back
to the payer ([Stellar MPP channel guide](https://developers.stellar.org/docs/build/agentic-payments/mpp/channel-guide)).
MPP meters API calls by machines. PayPrint applies the same channel to physical
work: one commitment per printed layer, and the printer only moves after it.

PayPrint does not speak the MPP wire protocol: it has its own JSON API
([openapi.yaml](openapi.yaml)) and does not use the `@stellar/mpp` package. The
channel and the commitment bytes are the same, so an MPP-style client (an agent
ordering a print) is a plausible next step, not something built here. The MPP
guide uses USDC; PayPrint deposits native XLM through its SAC, which the contract
treats the same way.

## What was built during Stellar Hacks: Full Orbit

Everything in this repository was written during the hackathon. The repository
starts with the first commit on 2026-12-21 21:25 UTC, after the build window opened
on 2026-12-14; there was no earlier PayPrint code, prototype or design. The work went
in as stage branches and pull requests, all visible in the
[pull request history](https://github.com/grigoscope/payprint/pulls?q=is%3Apr).

Not written by us, used as published, with licenses in [Licenses](#licenses):

| Part | Source | How it is used |
|---|---|---|
| Payment channel contract | [`stellar-experimental/one-way-channel`](https://github.com/stellar-experimental/one-way-channel) at `25dea1b`, crate `contracts/channel` | Built unmodified to `contracts/channel.wasm` ([provenance and rebuild script](contracts/SOURCE.md)); PayPrint deploys and calls it |
| Stellar Go SDK, SQLite driver and their dependencies | [go.mod](go.mod) | Normal Go modules |
| three.js r188 | `web/static/vendor/three` | 3D layer view, copied unmodified |
| Varial wallet SDK 7.0.0 | `web/static/vendor/varial` | Wallet connection and signing, copied unmodified |
| Klipper and Moonraker | the `mainsail-crew/virtual-klipper-printer` image, pinned by digest in `integration/klipper/Dockerfile` | Only for the integration test of the printer adapter; pulled at test time, not in this repository |

Everything else is PayPrint's own: the Go server (job and payment rules, settlement,
commitment encoding, channel deploy/close and the `close_start` watcher, the
simulated and Moonraker printers, G-code parsing and per-layer pricing, REST and SSE
API, SQLite store), the browser app (commitment signing with WebCrypto, 3D and 2D
views, wallet mode, guided tour), the sample models and G-code generator, the demo
and test tools, the Docker setup, CI and the scheduled live-demo check.

## How to run

Requirements: Docker with Compose v2, and internet access to Stellar testnet
(`soroban-testnet.stellar.org`, `friendbot.stellar.org`).

```bash
docker compose up
```

The first start builds the image (a minute or two) and creates the operator account on
testnet. Then open **http://localhost:8080**, pick a model and press **Deposit and start printing**. If port
8080 is taken, use `PAYPRINT_PORT=8090 docker compose up` and open that port instead.

**Who pays the deposit.** Two options in the UI:

* **Demo account** (default, nothing to install): the server funds a throwaway testnet
  account with friendbot and deploys the channel from it.
* **My wallet**: install the [Varial](https://github.com/stellar/freighter) browser wallet
  (formerly Freighter), switch it to **Testnet**, press **Connect wallet**, then
  **Fund with friendbot** if the account is new. On **Sign deposit in wallet and start** the server builds
  the channel deploy transaction with your account as the source, Varial shows it and
  you sign it; the server checks it is exactly the transaction it built and submits
  it. Your account key never leaves the wallet. `close_start` is also signed in the
  wallet.

The main screen shows only the print, what you pay and what comes back. Channel and
transaction links, the signed amounts, the operator address and the **Payer calls
close_start** test button are under **On-chain details** in the Payment card; tick
**all events** above the log to see every per-layer event.

**Simulate a defect.** While a job prints, **Simulate a defect on this layer** draws a
failed layer (loose strands of filament) on the part and makes **Stop** pulse, so you
can see the moment a customer would stop. It changes only the view: the printer, the
payments and the settlement work exactly as without it.

![Simulated defect on layer 5 of the cube: loose strands of filament on the part, a note on the view says what Stop will settle, Stop pulses, the log shows the defect](docs/img/ui-defect.png)

**Your own G-code.** The third card, **Your G-code**, takes a sliced plain-text
G-code file from any slicer (PrusaSlicer, Orca, Cura, ...), up to 20 MB. No file at hand?
**Use a sample cup** loads [`hex-cup.gcode`](web/static/samples/hex-cup.gcode), a
30-layer twisted hexagonal cup. The server splits the file into layers (a new layer
starts when the nozzle extrudes above the current one, so Z hops do not count and no
slicer comments are needed) and prices every layer separately:

```
price = 0.02 XLM per layer + 0.2 XLM per metre of filament + 0.18 XLM per hour of moves
```

So the solid bottom of the cup costs about 0.041 XLM a layer and the thin walls
0.022 XLM. The 3D view draws the real toolpaths of each layer. Files with more than
400 layers are grouped into 400 payment steps.

![A G-code job stopped during layer 5: four printed layers of the sample cup (the solid bottom and the first wall layers, last one red), the purge line the file prints first, unpaid layers translucent; the operator gets exactly layers 1-4](docs/img/ui-gcode.png)

**A real printer (Klipper + Moonraker).** Set `PAYPRINT_PRINTER=moonraker` and
`PAYPRINT_MOONRAKER_URL=http://<printer>:7125`. The server then prints uploaded files
only, one job at a time. For each paid layer it sends exactly that layer's bytes of
the file through Moonraker's `POST /printer/gcode/script`, in chunks of 200 lines,
followed by `M400`, which returns only when the printer has finished every move. So
a layer counts as printed only when it physically is, and the next layer is not sent
until it is paid. On a stop, a payment timeout or the payer's `close_start`, sending
ends at the next chunk and a stop sequence runs: lift the nozzle 5 mm, heaters, fan
and motors off (`PAYPRINT_MOONRAKER_STOP_GCODE` replaces it). A printer error (Klipper
not homed, shut down) does not lose the layer: it is retried every 5 s, and the
customer can stop at any time. The adapter is tested on unchanged Klipper and
Moonraker with a simulated MCU (`make klipper`, below), not yet on a physical printer.

**A printer run by its operator: the printer agent (Bambu Lab).** Many printers are
not reachable from the internet, and someone has to load filament and take the part
off. With `PAYPRINT_PRINTER=agent` and `PAYPRINT_AGENT_TOKEN=<random, 24+ chars>` the
server waits for a **printer agent**: `payprint-agent` (one file, a Windows `.exe`
from `make agent-windows`) that the operator runs on a computer next to the printer.
It connects *out* to the server with the token (no open port, no router setup) and
opens the operator page in the browser on `127.0.0.1:8765`:

1. A customer uploads G-code. The order appears in the agent's queue, and the
   customer's page says it waits for the operator. **No deposit is possible until the
   operator presses Accept**; Decline closes the order with nothing locked.
2. After Accept, the customer's page deposits and signs layer by layer as usual. For
   each paid layer the server sends the agent a command and counts the layer printed
   only when the agent reports it physically done.
3. The operator presses **Part removed, printer free**; the customer sees it.

The agent drives a **Bambu Lab printer on the same network** (LAN-only mode with
Developer Mode on; IP, serial number and access code are entered on the operator page
and stay on that computer). It talks to the printer's own MQTT broker (TLS, port 8883)
for status and commands and uploads over its FTPS (port 990). Before upload it puts a
pause after every layer but the last: lift the nozzle 1 mm, `M400 U1`, go back down.
The printer stops at the end of each layer, and the agent resumes it only when the
server says the next layer is paid; Stop, a payment timeout or `close_start` cancel the
print. So the whole file is on the printer, but no layer starts before it is paid. The
agent also has a simulated printer, to try the whole flow with no hardware. For the
field test a second Railway service ran this mode. It was switched off after the test,
because orders there wait for an operator. To try it, start the server with the two
variables above and run `make agent` on the same or another computer.

**Environment variables:** none are required, and no secrets are needed. Optional
settings (layer time, pause/stop timeouts, port, the operator's testnet seed) are listed
with their defaults in [`.env.example`](.env.example). Copy it to `.env` to change them;
see [Configuration](#configuration).

**One-command demo without a browser** (full scenario on testnet, prints the
transaction hashes and checks the on-chain result). It starts its own server with a
temporary database, so it does not need `docker compose up` and does not touch it; run
it in another terminal if the server is up:

```bash
docker compose run --rm --entrypoint demo payprint
```

(same as `make demo-docker`), or with Go 1.27+ installed: `make demo`. The demo takes about a minute. It runs
two scenarios:

1. Four layers are printed, the customer signs layer 5, and presses **Stop: defect spotted**
   while it prints. The channel is closed with the layer-4 signature: the operator
   receives 4 layers' worth, and the aborted layer 5 and the rest go back to the
   customer.
2. **Wallet payer:** the payer opens the channel from their own key, the way the
   wallet flow does (server builds the transaction, the payer signs, the server
   submits). They pay 2 layers, then sign **`close_start`** themselves (an attempt to
   reclaim the deposit unilaterally). The server never holds this key, and its
   watcher still sees the event and closes the channel with the latest signature
   before the waiting period ends.

Both end with a check on-chain that the contract's `withdrawn` equals what was
signed and its `balance` is 0.

Other commands:

| Command | What it does |
|---|---|
| `make test` | Unit and HTTP tests with the race detector (no network) |
| `make integration` | Full cycle on testnet, restart recovery, interrupted deploy (~2 min) |
| `make klipper` | A paid G-code job on Klipper + Moonraker with a simulated MCU, in Docker (~5 min; needs a few free CPU cores, so not in CI: on shared CI runners the emulated MCU falls behind and Klipper shuts down with "Timer too close") |
| `make riskcheck` | Stage-0 check: deploy, sign in Go, compare with the contract's `prepare_commitment`, close |
| `make run` | Server without Docker (`go build` + `./bin/payprint`) |
| `make lint` | gofmt, go vet (CI also runs staticcheck) |

> **Testnet only.** With the default demo payer the **server creates and funds a
> throwaway payer account with friendbot** and deploys the channel from it, so you
> need no wallet. That is acceptable only because testnet XLM is free; the wallet
> option is the flow for real money. The code refuses any network passphrase other
> than testnet.

### Troubleshooting

| Symptom | Cause and fix |
|---|---|
| `port is already allocated` | Port 8080 is in use: `PAYPRINT_PORT=8090 docker compose up` |
| Start fails with a friendbot or RPC error | Public testnet services are down or rate limiting. Wait a minute and press **Retry**; `curl https://friendbot.stellar.org` shows whether friendbot answers |
| stellar.expert does not load | The explorer is down (it happened during the hackathon). In the UI each transaction has a **(JSON)** link to the same transaction on Horizon; for README hashes use `https://horizon-testnet.stellar.org/transactions/<hash>` |
| Explorer links in this README return "not found" | Testnet was reset. `make demo` produces fresh hashes; the server re-uploads the contract wasm on start |
| "This browser does not support WebCrypto Ed25519" | Use Chrome 137+, Firefox 129+ or Safari 17+, over `http://localhost` or https |
| "2D view (WebGL unavailable)" in the corner | WebGL is unavailable in this browser (common in VMs and remote desktops); the isometric 2D fallback shows the same state with the same colours, only without rotation. `?view=2d` forces it |
| "No Varial / Freighter wallet extension found" | Install the extension and reload, or use the demo payer |
| "The wallet is on PUBLIC; switch it to Testnet" | In Varial choose the Testnet network, then connect again |
| "payer account does not exist on testnet yet" | Press **Fund with friendbot** |

## What happens on-chain

```mermaid
sequenceDiagram
    participant B as Browser (customer)
    participant S as PayPrint server (operator)
    participant C as one-way-channel contract (testnet)
    B->>S: POST /jobs {model}  → layers + prices
    B->>B: generate ed25519 commitment key (stays in browser)
    alt wallet payer
        B->>S: POST /jobs/{id}/channel {public key, payer}
        S-->>B: unsigned deploy tx (source = payer)
        B->>B: Varial wallet signs it
        B->>S: POST /jobs/{id}/channel/submit {signed tx}
        S->>C: submit (only if its hash is the prepared one): deploy, deposit = full price
    else demo payer
        B->>S: POST /jobs/{id}/channel {public key}
        S->>C: deploy channel, deposit = full price (server-funded testnet account)
    end
    loop every layer
        B->>B: sign commitment(cumulative price through layer N)
        B->>S: POST /jobs/{id}/pay {amount, signature}
        S->>S: verify exactly like the contract, then print layer N
    end
    B->>S: POST /jobs/{id}/stop  (or all layers done / payment timeout)
    S->>C: close(latest amount, latest signature)
    C-->>S: operator receives the signed amount
    C-->>B: remaining deposit refunded to the payer
```

The commitment is the exact byte string the contract verifies
(`Commitment::to_xdr` in the contract source):
`ScVal::Map{amount: I128, channel: Address, domain: Symbol("chancmmt"), network: sha256(passphrase)}`.
It is implemented twice, in Go (`internal/chain/commitment.go`) and in the browser
(`web/static/commitment.js`). Both are pinned to the same golden vector that was
produced by the deployed contract's own `prepare_commitment` on testnet. The browser
builds the bytes itself and only signs the cumulative amounts from the price quote
it received when ordering, so a malicious server cannot get it to sign more.

### Testnet evidence

Contract: [`stellar-experimental/one-way-channel`](https://github.com/stellar-experimental/one-way-channel)
at commit [`25dea1b`](https://github.com/stellar-experimental/one-way-channel/commit/25dea1b303495a7a4184af7605bbb7671ff08da6),
crate `contracts/channel`, unmodified. The wasm is committed as `contracts/channel.wasm`, together with its
[provenance and a rebuild script](contracts/SOURCE.md).

| | |
|---|---|
| Channel wasm hash | `63aecf7c81b5d2eba31bb080322cf60e378a0dbbd89656df3e2007522526fc92` |
| Wasm upload tx | [`326d0d61…23ba`](https://stellar.expert/explorer/testnet/tx/326d0d61062db6b7d141bc0c7387e43448ec035b2bbb3f34909103fd62b123ba) |
| Token | native XLM via SAC [`CDLZFC3S…GCYSC`](https://stellar.expert/explorer/testnet/contract/CDLZFC3SYJYDZT7K67VZ75HPJVIEUVNIXF47ZG2FB2RMQQVU2HHGCYSC) |

Run of `make demo` against `docker compose up` on 2026-12-21 (UTC), full log in
[`docs/demo-docker.log`](docs/demo-docker.log):

| Scenario | Channel | Transactions | Result |
|---|---|---|---|
| Stop after 4 of 20 layers | [`CBLCZ3JY…HO5N`](https://stellar.expert/explorer/testnet/contract/CBLCZ3JYRDP7UT4NJKMXLXLWENDT4FGIWGYMBUWDDIRCNM2Q276DHO5N) | open [`9c48fb75…db0a`](https://stellar.expert/explorer/testnet/tx/9c48fb758a27c5b0968dabd0f7b07b762a59e81e5c8d956d8f81bdd3a17edb0a), close [`e931330c…ecf`](https://stellar.expert/explorer/testnet/tx/e931330cb977a4964bcb515f91093b3aee4c704d2bed5263595ba74f61aa0ecf) | operator 0.72 XLM, payer refund 2.88 XLM |
| Payer `close_start` after 2 layers | [`CCIJSP2K…OYDV`](https://stellar.expert/explorer/testnet/contract/CCIJSP2KBA5RQBSGIAJEZ7OLQKLSDCCVQQZ3BJYHM3DWDX37DPZFOYDV) | open [`2951316c…7df6`](https://stellar.expert/explorer/testnet/tx/2951316c6b8f022b7a916019c85864d04e631c5859c3773f6eb1a532f8177df6), close_start [`c6158854…39e1`](https://stellar.expert/explorer/testnet/tx/c6158854e04fdf791cbfaf43079133d91a95405b9d247e980823255b8b4339e1), close [`94286ca1…74fb9`](https://stellar.expert/explorer/testnet/tx/94286ca17dc8637f917b45ac60f940b80121e7422006b3d22002715acc274fb9) | watcher closed before the waiting period: operator 0.36 XLM, payer refund 3.24 XLM |

Fair stop, `make demo` on 2026-12-22 (UTC), log in [`docs/demo-fair-stop.log`](docs/demo-fair-stop.log):
layer 5 was signed (0.9 XLM signed in total) and aborted by Stop, and the contract
paid out only the 4 printed layers.

| Scenario | Channel | Transactions | Result |
|---|---|---|---|
| Stop during layer 5 of 20 | [`CALGY2KO…WF5D`](https://stellar.expert/explorer/testnet/contract/CALGY2KOMDBFLGF63A5VDOSEOMEBOTKXE3HHFOWMDD7NPN4FIPOJWF5D) | open [`278ef8ff…cd45`](https://stellar.expert/explorer/testnet/tx/278ef8ff0b97cdbcf3629677b55c934ead5c9fc06a3264b17d100e7b66dccd45), close [`7fd3e61f…8d39e`](https://stellar.expert/explorer/testnet/tx/7fd3e61f01b6c10cd7d5e00c15ec288d84344c3d3d52b3186415c34656b8d39e) | on-chain `withdrawn` 0.72 XLM (signed 0.9), payer refund 2.88 XLM |

Wallet payer, `make demo` on 2026-12-22 (UTC), log in [`docs/demo-wallet.log`](docs/demo-wallet.log):
the server built the deploy and `close_start` transactions, the payer's own key signed
both (as a wallet would), and the server never held that key.

| Scenario | Channel | Transactions | Result |
|---|---|---|---|
| Wallet payer: open, 2 layers, payer `close_start` | [`CCAHXERH…E7PM7`](https://stellar.expert/explorer/testnet/contract/CCAHXERHPYAWOABHBJ6ZEIZSK46K4JN2Y27SDVM2XGVCLFX2BBIE7PM7) | open [`d57c47bd…ee45`](https://stellar.expert/explorer/testnet/tx/d57c47bd42818d9ba66124d8d44b7e508822d663d16742a37bb3999ba0b1ee45), close_start [`da8be7f8…102b`](https://stellar.expert/explorer/testnet/tx/da8be7f8edc1e6b69aa85f75a088ad5c26bb5214181bf644dae2e23402a9102b), close [`49a73f8a…0d27`](https://stellar.expert/explorer/testnet/tx/49a73f8a7b1c52cb8ed33fa63ae016adfecd3b871a0b03700434882b44690d27) | funder = payer `GCZHXSAD…PA6O`; operator 0.36 XLM, payer refund 3.24 XLM |

Stellar testnet is reset from time to time. After a reset these links stop
resolving, but `make demo` produces fresh ones, and the server re-uploads the wasm
automatically if it is missing.

## Rules the server enforces

* **No valid signature for a layer, no printing.** The printer is driven only
  for layers covered by the latest accepted commitment.
* **Pay for what was printed.** A stop during a signed layer aborts it and settles on
  the earlier signature, so the aborted layer is not charged. Two cases use the
  latest signature instead: the payer's own `close_start` (an attempt to take the
  deposit back unilaterally), and a stop before the first layer finished, so the rest
  of the deposit is returned in the same transaction.
* **No payment for `PAYPRINT_PAUSE_AFTER` (15 s): pause. For
  `PAYPRINT_STOP_AFTER` (60 s): stop and close** with the last signature.
* A payment is rejected (HTTP 409/422, state unchanged) if the amount is **lower
  than or equal to** the last one, **above the deposit**, not exactly the next
  layer's cumulative price, or the signature is by **another key**, for **another
  channel** or network, or for another amount.
* **Idempotent:** re-sending the last accepted payment returns `replay: true`;
  `stop` and `channel` can be repeated; `POST /jobs` honours `Idempotency-Key`.
* **Restart-safe:** jobs, the last signature and the event log live in SQLite.
  After a restart printing continues, pending closes are retried, and a job that
  was mid-deploy adopts the channel if the deploy landed.
* **`close_start` watch:** the contract lets the payer start a unilateral close.
  After `refund_waiting_period` ledgers (120, about 10 min) they can take the whole
  balance, including what they already signed over. The server polls `getEvents`
  for every open channel. A `close` event whose effective ledger lies in the future
  is the payer's `close_start`, and it triggers an immediate close with the latest
  commitment. The close is retried with backoff until it lands.
* Amounts are integers in stroops everywhere (Go `int64`, JSON integers, JS `BigInt`
  for encoding). No floats.

## Architecture

One Go binary: REST + SSE API, static UI, SQLite, testnet client. No other services.

```
cmd/payprint        server
cmd/demo            browser-less demo client (in-process server or -server URL)
cmd/riskcheck       stage-0 feasibility check of the contract from Go
internal/job        domain: models, integer pricing, states, payment rules (pure)
internal/service    job runner: print loop, pause/stop timers, close with retry, recovery
internal/store      SQLite (modernc.org/sqlite, no cgo): job snapshots, event log, idempotency keys
internal/api        HTTP handlers, SSE with Last-Event-ID replay      → openapi.yaml
internal/chain      Soroban client on go-stellar-sdk: deploy, invoke, simulate, events, commitments
internal/testnet    service.Channels on testnet + close_start watcher
internal/gcode      G-code slicer: layer byte ranges, filament, machine time, toolpath preview
internal/printer    Printer interface: Simulator, Moonraker (Klipper), and Agent (a printer behind payprint-agent)
cmd/payprint-agent  printer agent for the operator's computer (Windows .exe via make agent-windows)
internal/agent      agent: server connection, command handling, operator page, simulated printer
internal/bambu      Bambu Lab LAN driver: minimal MQTT 3.1.1 over TLS, implicit FTPS, layer pauses, 3MF
internal/app        wiring shared by server, demo and integration test
web/static          index.html, app.js, commitment.js, keystore.js, wallet.js (Varial), scene.js (Three.js), flatscene.js (isometric 2D fallback)
contracts           channel.wasm (pinned upstream build), SOURCE.md
integration         testnet tests (build tag `integration`)
```

API (full spec in [`openapi.yaml`](openapi.yaml)):

| Method | Path | |
|---|---|---|
| GET | `/health` | status, operator account, timing |
| GET | `/models` | price list for quoting |
| POST | `/jobs` | `{model: cube\|vase}` → layers and prices |
| POST | `/jobs/gcode?name=` | body: a G-code file → a job priced per layer from the file |
| GET | `/jobs/{id}/preview` | toolpaths per layer of an uploaded file, for the 3D view |
| POST | `/jobs/{id}/channel` | `{commitment_key}` → deploys the channel (demo payer); `{commitment_key, payer}` → unsigned deploy tx for the payer's wallet |
| POST | `/jobs/{id}/channel/submit` | `{signed_tx}` → submits the wallet-signed deploy tx |
| POST | `/jobs/{id}/payer-tx`, `/jobs/{id}/payer-tx/submit` | build / submit a wallet-signed `close_start` or `refund` |
| POST | `/testnet/fund` | `{address}` → friendbot funding for a wallet account |
| POST | `/jobs/{id}/pay` | `{amount, signature}` for the next layer |
| POST | `/jobs/{id}/stop` | stop and close with the last signature |
| GET | `/jobs/{id}` | state |
| GET | `/jobs/{id}/events` | SSE: progress and payments |
| POST | `/demo/jobs/{id}/payer-close-start` | demo only: the server, as payer, calls `close_start` |
| GET | `/agent` | printer agent mode: is the operator's printer online, and its state |
| POST | `/agent/poll` | agent only (`Authorization: Bearer <token>`): acks, results and status in; commands and the operator queue out (long poll) |
| GET | `/agent/jobs/{id}`, `/agent/jobs/{id}/gcode` | agent only: a job's layer byte ranges and its G-code file |
| POST | `/agent/jobs/{id}/accept`, `/decline`, `/part-ready` | agent only: the operator's decisions |

The UI is a static page (vanilla JS, three.js r188 and the Varial wallet SDK vendored). The commitment
private key is a non-extractable WebCrypto Ed25519 key kept in IndexedDB, so it
survives a reload and never leaves the browser. It needs a browser with WebCrypto
Ed25519 (Chrome 137+, Firefox 129+, Safari 17+). Without WebGL (or with `?view=2d`) it falls back
to an isometric 2D view drawn on a plain canvas. `/#watch=<job id>` is a read-only view. `tour.js` is the first-visit
tour: nine steps, keyboard (← → Esc), shown once per browser and never over an order
in progress.

![The guided tour on the step about the 3D view: the rest of the page is dimmed, the viewer is outlined, the card explains per-layer signing and has Back / Next / Skip](docs/img/ui-tour.png)

## Configuration

See [`.env.example`](.env.example). Copy it to `.env` to override; `docker compose`
picks it up if present. `PAYPRINT_RECIPIENT_SECRET` is the operator's **testnet**
seed; if empty, one is generated on first start and kept in the SQLite volume.
Secrets are never logged or returned by the API, and `.env` is git-ignored.

**Running a public demo.** Every new job deploys its channel from a fresh
friendbot-funded account, so two guards keep one script from using up a public
server: `PAYPRINT_LIMIT_PER_HOUR` (default 60) caps new jobs and friendbot calls per
client address, answered with `429` and `Retry-After`; `PAYPRINT_MAX_OPEN_JOBS`
(default 20) caps jobs in progress at once, answered with `503` while the job stays
new and can be started later. Behind a hosting proxy, `PAYPRINT_CLIENT_IP_HEADER`
names the header the proxy puts the client address in. The live demo on Railway uses
`X-Real-IP`: there the last `X-Forwarded-For` entry is one of Railway's edge nodes, not
the client, which a test on the live demo showed. Orders that are priced but never
started hold no channel and no money; `PAYPRINT_NEW_JOB_TTL` (default `24h`, `0` keeps
them) deletes them that long after their last change, at startup and every 10 minutes.

**Printer agent mode.** `PAYPRINT_PRINTER=agent` needs `PAYPRINT_AGENT_TOKEN` (at least
24 characters, for example `openssl rand -hex 20`); give the same token to the
operator for their agent. It is a secret: it is compared in constant time and never
logged. Only uploaded G-code can be ordered, one job prints at a time, and every order
waits for the operator. The agent keeps its settings (server, token, printer IP,
serial, access code) in the user's config folder (`%AppData%\PayPrintAgent` on
Windows); the operator page listens on `127.0.0.1` only, checks the Host header and
needs a per-run token for every change, so another web page cannot drive it.

## Tests and what was verified

| Layer | How | Network |
|---|---|---|
| Commitment encoding | golden bytes from on-chain `prepare_commitment` (Go test + in-browser self-test) | no |
| Payment rules, all rejections | `internal/job`, `internal/service` (each rejection rule) | no |
| Pause, timeout, stop, close retry, restart recovery, concurrency | `internal/service` with a test-only fake chain (`internal/fakechain`) | no |
| HTTP API, error codes, SSE replay; per-client limit (a spoofed `X-Forwarded-For` does not help), cap on jobs in progress | `internal/api` | no |
| G-code: layer ranges cover the file exactly, Z hops, relative and absolute extrusion, grouping, limits | `internal/gcode` | no |
| Real printer: each paid layer sent byte for byte then `M400`, nothing unpaid sent, stop mid-layer runs the stop sequence, printer errors retried, one job at a time | `internal/printer`, `internal/service` with a fake Moonraker | no |
| On Klipper itself: after each paid layer the toolhead and extruder are exactly where the paid bytes end, an unpaid layer does not move the printer, Stop lifts the nozzle 5 mm and turns heaters, fan and motors off (read back from Klipper) | `make klipper`: unchanged Klipper and Moonraker, MCU emulated in simulavr ([`integration/klipper`](integration/klipper)) | no |
| Printer agent: no deposit before the operator accepts, decline closes the order, layers wait while the agent is offline, commands resent and not printed twice, stop reaches the printer, part ready | `internal/service`, `internal/agent` (agent against the real HTTP API) | no |
| Bambu Lab driver: a pause after every layer but the last, start, resume per paid layer, stop, wrong access code | `internal/bambu` against a fake printer (TLS MQTT broker, FTPS with TLS session reuse) | no |
| One transaction in flight per account (no shared sequence numbers when jobs settle together) | `internal/chain` with a fake RPC that enforces the sequence rule | no |
| Wallet open: build, sign, hash check, submit; recovery if the send times out | `internal/service`, `internal/api` | no |
| Full cycle, wallet payer (open and close_start from the payer's own key), unfunded payer and foreign signature refused, payer close_start, three jobs stopped at once settle on the first attempt, restart mid-job, interrupted deploy | `make integration` | testnet |
| Browser-less end-to-end | `make demo` / container demo | testnet |

CI ([`.github/workflows/ci.yml`](.github/workflows/ci.yml)) runs gofmt, go vet,
staticcheck, `node --check` for the UI, the unit tests with `-race`, the build, a
check that `contracts/channel.wasm` matches the pinned hash, and `docker build`.
The testnet integration test is a separate manual workflow
([`testnet.yml`](.github/workflows/testnet.yml)), because it depends on public
testnet services.
[`live-demo.yml`](.github/workflows/live-demo.yml) runs the browser-less demo
against the live demo once a day.

The UI was driven against testnet from `docker compose up`, both in headless Chrome
with WebGL (SwiftShader) and in a browser without WebGL (2D fallback). Covered: order,
auto-signing, pause on withheld payment and resume, page reload mid-job, stop, demo
close_start, a server container restart mid-job, and server-down errors. Every run
closed on-chain with the expected amounts and no console errors. The G-code flow was
driven the same way: sample upload, printing, reload mid-job, Stop during layer 5
(the operator got exactly layers 1-4 on-chain), once with the simulator and once with
`PAYPRINT_PRINTER=moonraker` against a fake Moonraker (layers sent, stop sequence run).
The screenshots in this README were retaken after the last UI change with a headless
Chrome driven over the DevTools protocol, each from a real testnet order (the wallet
screenshot is older: it needs the wallet stub). The tour was checked at 1280 and 375 px
wide and in Chrome with WebGL.

The wallet flow was driven the same way, with a test stub standing in for the
extension: it answers the wallet SDK's `postMessage` protocol and signs with a
throwaway testnet key outside the page. Covered: connect, network check, friendbot
funding, deposit signed in the "wallet", printing, `close_start` signed in the
"wallet", and the operator's close. The stub is not part of the repository.

The real Varial extension was then checked by hand on the live demo (Chrome, Varial
on Testnet, a new account funded with friendbot): the channel deploy and deposit of
3.6 XLM was signed in Varial and sent from the wallet's own account
([open tx](https://stellar.expert/explorer/testnet/tx/70023a05e9cc67f297203cef0fd27129a464ed7fa71b04ef38b25d3e3803784d)),
all 20 layers were signed in the browser and printed, and the operator closed the
channel on-chain for 3.6 XLM
([close tx](https://stellar.expert/explorer/testnet/tx/c61f0a9f8e0d0e9b14c86bf20ec8263ed14a9b939457040a289b924bcc85f0a9)).
The wallet balance afterwards was exactly 10000 − 3.6 − the network fee. Stop with a
refund and `close_start` were not repeated with the real extension (both are covered
on testnet by the stub run and the integration tests).

![Wallet mode: the deposit was signed in the wallet; the channel's funder is the connected account](docs/img/ui-wallet.png)

![Full page after Stop during layer 5 of 20: 4 layers printed (gold, the last one marked red), 5 signed; the aborted layer is not charged, so the operator gets 0.72 XLM and 2.88 XLM is refunded; unpaid layers are a wireframe](docs/img/ui-3d-stopped.png)

## Field test with a real printer owner

On 30 December 2026 we ran PayPrint with a real printer owner. The owner had a Bambu
Lab H2S on a home network and ran `payprint-agent.exe` on a Windows PC. The customer
used a browser on another computer. Both used a separate PayPrint server in agent
mode, switched off after the test.

**Video of the test:** https://youtu.be/VcXzbZHSons (3:45, muted, participants
blurred, waiting sped up).

What worked:

* The whole paid flow across two real computers. The customer uploaded G-code and the
  order appeared at the owner. Nothing was locked until the owner pressed Accept.
  Then came the deposit, a signed payment per layer and one settlement transaction on
  testnet. All 30 of 30 layers were paid, printed on the agent's simulated printer.
* The agent connected to the real H2S over the LAN. It read the printer's status
  and uploaded a file to it.

What did not:

* Starting the print. Bambu firmware rejects print commands from third-party
  software unless the printer is in LAN-only mode with Developer Mode on ("MQTT
  command verification failed"). We did not get the print to start in the time we had.
* The test also found two bugs in how Bambu Studio files were handled, and both are
  fixed. The start sequence was counted as layer 1, and relative extrusion was not
  restored after a pause.

What we learned: G-code is the wrong thing to send. The customer has to slice for a
printer they do not own. Colours, material, AMS slots and print settings are the
owner's decisions, and the owner knows the machine. We found this too late in the
hackathon to rebuild, so PayPrint is submitted as it is.

### Next version

1. The customer sends an STL with print wishes: colours, material, infill, quantity
   and deadline.
2. A chat opens between the customer and the printer owner for questions.
3. The owner slices and sends a quote with a per-layer price.
4. Then printing is paid per layer through a Stellar payment channel, as now.

## Limitations and what is mocked

Stated plainly, so nothing here is mistaken for production-ready:

* **The printer is simulated by default.** `printer.Simulator` waits
  `PAYPRINT_LAYER_TIME` per layer. The Moonraker adapter for real Klipper printers is
  tested on unchanged Klipper and Moonraker with a simulated MCU (one microstep and
  no thermal model, so heating is not waited for), not on hardware yet. It streams G-code
  through the API, so the printer stops briefly at every layer end (`M400`) and
  while the next layer is signed; a production driver would rather upload the file
  and gate layers with a Klipper macro. After a server restart mid-layer, that layer
  is sent again from its start.
* **The defect is simulated.** There is no camera or failure detection: **Simulate a
  defect** only draws a failed layer in the browser. Stopping is always the
  customer's decision.
* **The Bambu Lab driver has not printed on a real printer yet.** On a real H2S it
  connected, read the status and uploaded a file, but the print did not start (see
  [Field test with a real printer owner](#field-test-with-a-real-printer-owner)).
  Layer pauses are tested against a fake printer. The fake speaks the same LAN protocols (MQTT over TLS, implicit FTPS that refuses a
  data connection without TLS session reuse, like the printer) and prints up to each
  `M400 U1`. The real printer must be in LAN-only mode with Developer Mode on. The
  start command (`project_file` with a minimal `.gcode.3mf`, or `gcode_file`) and the
  storage path can be switched on the operator page, because they differ between
  models and firmware. Each layer end is a short pause with the nozzle lifted 1 mm,
  which can leave a mark on the surface; with automatic signing the pause lasts a
  few seconds. The customer's G-code must be sliced for that printer.
* **The agent's operator decides.** Accept, decline and "part removed" are the
  operator's word; nothing checks the bed. The agent is one operator for one printer.
* **G-code, not STL.** Upload a file sliced for your printer; there is no slicing on
  the server. Arcs (`G2`/`G3`) are timed as straight moves, and the time estimate
  ignores acceleration and heating, which only shifts prices slightly.
* **Demo payer mode holds a payer key.** In the default mode the server creates a
  payer account per job with friendbot, deploys the channel from it and stores that
  testnet secret in SQLite (used only for the demo `close_start` button). The
  wallet mode has no such key: the payer signs the deposit and `close_start` in
  Varial. The commitment key is generated and kept in the browser in both modes.
* **Wallet transactions are built by the server.** The wallet shows the deploy
  transaction (recipient, amount, contract) for the payer to check before signing;
  the server only submits a transaction whose hash matches the one it built.
* **The contract is not audited** (upstream says so), and neither is this code.
* **API is unauthenticated.** Job ids are random 64-bit values. Anyone who knows an
  id can read the job or stop it. Stopping is harmless to the customer's money
  (it closes with what they signed), but a real deployment should require a
  signature by the commitment key for `stop`.
* **If nothing was paid**, the operator has no signature to close with. The payer
  reclaims the deposit with `close_start` and, after the waiting period, `refund`,
  as the contract intends. A wallet payer can build both through
  `POST /jobs/{id}/payer-tx`; the UI has a button only for `close_start`.
* **Granularity is one layer.** A stop during the first layer still charges that
  layer (there is no earlier signature to settle on). A partly printed layer is
  never charged pro rata.
* **Deposit = full price**, which keeps the demo simple. The contract supports
  `top_up`, so a rolling smaller deposit would work too.
* The close_start watcher polls (`PAYPRINT_WATCH_EVERY`, 5 s). If the server is down
  longer than the waiting period (about 10 min at 120 ledgers), the operator can
  lose unclosed funds. That is an inherent property of the channel design, and the
  waiting period is configurable.
* If the server crashes after a close transaction lands but before it is recorded,
  the restart sends close again. That is safe (the contract pays only the
  difference), but the recorded close tx hash is the second one.

## Licenses

PayPrint is Apache-2.0 ([LICENSE](LICENSE)). `contracts/channel.wasm` is built
unmodified from stellar-experimental/one-way-channel (Apache-2.0).
`web/static/vendor/three` is three.js r188 (MIT, license file alongside).
`web/static/vendor/varial` is the Varial wallet SDK, `@stellar/varial-sdk` 7.0.0
(Apache-2.0, license and notice alongside), copied unmodified.
