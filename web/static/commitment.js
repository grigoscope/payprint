// Commitment encoding and signing, in the browser.
//
// The client builds the exact bytes the one-way-channel contract verifies
// (Commitment::to_xdr in contracts/channel/src/lib.rs) and signs them with
// its own ed25519 key. It never signs bytes supplied by the server.
//
//   ScVal::Map({ amount: I128, channel: Address(contract),
//                domain: Symbol("chancmmt"), network: Bytes(sha256(passphrase)) })

export const TESTNET_PASSPHRASE = "Test SDF Network ; September 2015";

const SCV_I128 = 10, SCV_BYTES = 13, SCV_SYMBOL = 15, SCV_MAP = 17, SCV_ADDRESS = 18;
const SC_ADDRESS_CONTRACT = 1;
const STRKEY_CONTRACT = 2 << 3;

class XdrWriter {
  constructor() { this.chunks = []; }
  u32(n) { const b = new Uint8Array(4); new DataView(b.buffer).setUint32(0, n); this.chunks.push(b); }
  i64(v) { const b = new Uint8Array(8); new DataView(b.buffer).setBigInt64(0, v); this.chunks.push(b); }
  u64(v) { const b = new Uint8Array(8); new DataView(b.buffer).setBigUint64(0, v); this.chunks.push(b); }
  fixed(bytes) { this.chunks.push(bytes); }
  varBytes(bytes) {
    this.u32(bytes.length);
    this.chunks.push(bytes);
    const pad = (4 - (bytes.length % 4)) % 4;
    if (pad) this.chunks.push(new Uint8Array(pad));
  }
  bytes() {
    const len = this.chunks.reduce((n, c) => n + c.length, 0);
    const out = new Uint8Array(len);
    let off = 0;
    for (const c of this.chunks) { out.set(c, off); off += c.length; }
    return out;
  }
}

const utf8 = (s) => new TextEncoder().encode(s);

function symbol(w, s) { w.u32(SCV_SYMBOL); w.varBytes(utf8(s)); }

/** Network id = sha256(passphrase). */
export async function networkId(passphrase = TESTNET_PASSPHRASE) {
  return new Uint8Array(await crypto.subtle.digest("SHA-256", utf8(passphrase)));
}

/** Decode a C... contract strkey to its 32 raw bytes (checks version and CRC). */
export function decodeContractId(strkey) {
  const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567";
  let bits = 0, value = 0;
  const out = [];
  for (const ch of strkey) {
    const idx = alphabet.indexOf(ch);
    if (idx < 0) throw new Error("invalid strkey character");
    value = (value << 5) | idx;
    bits += 5;
    if (bits >= 8) { out.push((value >>> (bits - 8)) & 0xff); bits -= 8; }
  }
  const raw = Uint8Array.from(out);
  if (raw.length !== 35 || raw[0] !== STRKEY_CONTRACT) throw new Error("not a contract id");
  const crc = crc16xmodem(raw.subarray(0, 33));
  if (raw[33] !== (crc & 0xff) || raw[34] !== (crc >> 8)) throw new Error("strkey checksum mismatch");
  return raw.slice(1, 33);
}

function crc16xmodem(bytes) {
  let crc = 0;
  for (const b of bytes) {
    crc ^= b << 8;
    for (let i = 0; i < 8; i++) crc = crc & 0x8000 ? ((crc << 1) ^ 0x1021) & 0xffff : (crc << 1) & 0xffff;
  }
  return crc;
}

/** Commitment bytes for a cumulative amount (BigInt or integer number, stroops). */
export function commitmentBytes(netId, channelId, amount) {
  const a = BigInt(amount);
  if (a < 0n) throw new Error("negative amount");
  const w = new XdrWriter();
  w.u32(SCV_MAP); w.u32(1); w.u32(4);           // Some(map), 4 entries
  symbol(w, "amount");  w.u32(SCV_I128); w.i64(0n); w.u64(a);
  symbol(w, "channel"); w.u32(SCV_ADDRESS); w.u32(SC_ADDRESS_CONTRACT); w.fixed(decodeContractId(channelId));
  symbol(w, "domain");  symbol(w, "chancmmt");
  symbol(w, "network"); w.u32(SCV_BYTES); w.varBytes(netId);
  return w.bytes();
}

export const hex = (bytes) => Array.from(bytes, (b) => b.toString(16).padStart(2, "0")).join("");

/** Sign a commitment with a WebCrypto Ed25519 private key; returns hex. */
export async function signCommitment(privateKey, netId, channelId, amount) {
  const msg = commitmentBytes(netId, channelId, amount);
  const sig = await crypto.subtle.sign({ name: "Ed25519" }, privateKey, msg);
  return hex(new Uint8Array(sig));
}

// Same vector as internal/chain/commitment_test.go, produced on testnet by
// the contract's own prepare_commitment(10000000).
const GOLDEN = {
  channel: "CB3XAXVFDQOZVB7AOOAKPGFHM4FIP6ROOLANY76ZXXP3CISPZHFSITEI",
  amount: 10000000,
  hex: "0000001100000001000000040000000f00000006616d6f756e7400000000000a000000000000000000000000009896800000000f000000076368616e6e656c00000000120000000177705ea51c1d9a87e07380a798a7670a87fa2e72c0dc7fd9bddfb1224fc9cb240000000f00000006646f6d61696e00000000000f000000086368616e636d6d740000000f000000076e6574776f726b000000000d00000020cee0302d59844d32bdca915c8203dd44b33fbb7edc19051ea37abedf28ecd472",
};

/** Checks the encoder against the on-chain golden vector. */
export async function selfTest() {
  const got = hex(commitmentBytes(await networkId(), GOLDEN.channel, GOLDEN.amount));
  return got === GOLDEN.hex;
}

/** Whether this browser supports WebCrypto Ed25519. */
export async function ed25519Supported() {
  try {
    await crypto.subtle.generateKey({ name: "Ed25519" }, false, ["sign", "verify"]);
    return true;
  } catch {
    return false;
  }
}
