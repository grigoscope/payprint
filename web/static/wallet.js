// Payer wallet through the Varial (formerly Freighter) browser extension.
// The vendored SDK (vendor/varial/index.min.js) sets window.freighterApi and
// talks to the extension with window.postMessage. The wallet holds the
// payer's account key; this page only ever sees signed transactions.

const sdk = () => window.freighterApi;

function unwrap(r, what) {
  if (r?.error) throw new Error(`${what}: ${r.error.message || r.error}`);
  return r;
}

/** True if the wallet extension answers. */
export async function walletAvailable() {
  if (!sdk()) return false;
  try {
    return !!(await sdk().isConnected())?.isConnected;
  } catch {
    return false;
  }
}

/**
 * Asks the wallet for access and checks it is on the network the server
 * uses. Returns the payer's account address (G...).
 */
export async function connectWallet(passphrase) {
  if (!(await walletAvailable())) {
    throw new Error("No Varial / Freighter wallet extension found in this browser.");
  }
  const { address } = unwrap(await sdk().requestAccess(), "Wallet refused access");
  if (!address) throw new Error("The wallet did not share an account.");
  const net = unwrap(await sdk().getNetworkDetails(), "Could not read the wallet network");
  if (net.networkPassphrase !== passphrase) {
    throw new Error(`The wallet is on ${net.network || "another network"}; switch it to Testnet.`);
  }
  return address;
}

/** Signs a prepared transaction in the wallet; returns the signed XDR. */
export async function signInWallet(tx, address) {
  const r = unwrap(await sdk().signTransaction(tx.xdr, { networkPassphrase: tx.network_passphrase, address }), "Wallet did not sign");
  if (!r.signedTxXdr) throw new Error("The wallet returned no signed transaction.");
  if (r.signerAddress && r.signerAddress !== address) throw new Error(`Signed by ${r.signerAddress}, expected ${address}.`);
  return r.signedTxXdr;
}
