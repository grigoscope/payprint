# AGENTS.md

Instructions for running and checking PayPrint, for people and coding agents.
Everything runs on **Stellar testnet** only; no secrets or wallets are needed (the
UI can optionally use the Varial browser wallet on Testnet; the default demo payer needs none).

## Run

```bash
docker compose up                                   # UI and API on http://localhost:8080
PAYPRINT_PORT=8090 docker compose up                # if 8080 is taken
```

Ready when `curl -s localhost:8080/health` returns `"status":"ok"`.

## Demo without a browser (about one minute, needs testnet access)

```bash
docker compose run --rm --entrypoint demo payprint  # or: make demo (Go 1.27+)
```

It must end with `DEMO OK`. It prints the channel contract IDs and transaction hashes
(open, close_start, close) with stellar.expert links, and checks on-chain that the
contract's `withdrawn` equals the signed amount and its `balance` is 0.

## Tests

```bash
make test          # unit + HTTP tests, race detector, no network
make lint          # gofmt, go vet
make integration   # testnet: full cycle, restart recovery, interrupted deploy (~2 min)
make klipper       # Docker: a paid G-code job on Klipper + Moonraker, simulated MCU (~5 min)
```

## Layout

- `cmd/payprint`: server; `cmd/demo`: browser-less demo; `cmd/riskcheck`: contract feasibility check
- `internal/job`: payment rules (pure); `internal/service`: print loop, timers, close, recovery
- `internal/chain`, `internal/testnet`: Soroban client, channel backend, close_start watcher
- `internal/gcode`: G-code layers and prices; `internal/printer`: simulator and Moonraker (Klipper)
- `internal/api` + `openapi.yaml`: REST and SSE; `web/static`: UI (vanilla JS, three.js)
- `contracts/channel.wasm`: unmodified upstream one-way-channel build, see `contracts/SOURCE.md`

## Conventions

- Amounts are integer stroops everywhere. Never use floats for money.
- The code refuses any network other than testnet; keep it that way.
- Never commit `.env` or seeds. The operator seed is generated into the SQLite volume.
- Wallet flow: the server builds unsigned transactions, the wallet signs, and the server
  submits only a transaction whose hash matches (`chain.SubmitSigned`). Never accept
  or store payer secrets in that flow.
- Known limitations (simulated printer, server-held demo payer key, unaudited contract)
  are listed in README.md, "Limitations and what is mocked".
