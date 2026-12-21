// Package contracts embeds the prebuilt one-way-channel wasm (see SOURCE.md).
package contracts

import _ "embed"

// ChannelWasm is contracts/channel.wasm, built from upstream commit 25dea1b.
//
//go:embed channel.wasm
var ChannelWasm []byte
