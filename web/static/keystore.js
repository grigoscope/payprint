// The commitment private key never leaves the browser. It is generated as a
// non-extractable WebCrypto key and kept in IndexedDB (structured clone of
// the CryptoKey), so even this page's own JS cannot export it.

const DB = "payprint", STORE = "keys";

function open() {
  return new Promise((resolve, reject) => {
    const req = indexedDB.open(DB, 1);
    req.onupgradeneeded = () => req.result.createObjectStore(STORE);
    req.onsuccess = () => resolve(req.result);
    req.onerror = () => reject(req.error);
  });
}

async function tx(mode, fn) {
  const db = await open();
  return new Promise((resolve, reject) => {
    const t = db.transaction(STORE, mode);
    const req = fn(t.objectStore(STORE));
    t.oncomplete = () => resolve(req.result);
    t.onerror = () => reject(t.error);
  });
}

/** Creates a new key pair for a job; returns { privateKey, publicHex }. */
export async function createKey(jobId) {
  const kp = await crypto.subtle.generateKey({ name: "Ed25519" }, false, ["sign", "verify"]);
  const pub = new Uint8Array(await crypto.subtle.exportKey("raw", kp.publicKey));
  const publicHex = Array.from(pub, (b) => b.toString(16).padStart(2, "0")).join("");
  const rec = { privateKey: kp.privateKey, publicHex };
  await tx("readwrite", (s) => s.put(rec, jobId));
  return rec;
}

/** Loads a job's key, or null. */
export async function loadKey(jobId) {
  return (await tx("readonly", (s) => s.get(jobId))) || null;
}
