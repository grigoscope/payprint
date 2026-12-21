# contracts/channel.wasm

Built from [stellar-experimental/one-way-channel](https://github.com/stellar-experimental/one-way-channel)
(Apache-2.0), **not audited** upstream and not audited by us.

| | |
|---|---|
| Upstream commit | `25dea1b303495a7a4184af7605bbb7671ff08da6` ("Always require funder auth (#21)") |
| Crate | `contracts/channel` (we do not use `channel-factory`) |
| Toolchain | Docker image `rust:1.91`, target `wasm32v1-none`, `cargo build --locked --release` |
| sha256 | `63aecf7c81b5d2eba31bb080322cf60e378a0dbbd89656df3e2007522526fc92` |

The sha256 is also the on-chain wasm hash. Rebuild with `scripts/build-wasm.sh`.
The contract source is unmodified; PayPrint only calls it.
