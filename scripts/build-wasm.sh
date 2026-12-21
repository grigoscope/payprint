#!/usr/bin/env bash
# Rebuilds contracts/channel.wasm from the pinned upstream commit inside Docker.
# Not needed to run PayPrint: the built wasm is committed. Use it to verify.
set -euo pipefail
REPO=https://github.com/stellar-experimental/one-way-channel.git
COMMIT=25dea1b303495a7a4184af7605bbb7671ff08da6
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
git clone -q "$REPO" "$WORK/src"
git -C "$WORK/src" checkout -q "$COMMIT"
docker run --rm -v "$WORK/src":/work -w /work rust:1.91 bash -c \
  'rustup target add wasm32v1-none >/dev/null 2>&1 && cargo build --locked --release --target wasm32v1-none -p channel'
cp "$WORK/src/target/wasm32v1-none/release/channel.wasm" "$(dirname "$0")/../contracts/channel.wasm"
sha256sum "$(dirname "$0")/../contracts/channel.wasm"
