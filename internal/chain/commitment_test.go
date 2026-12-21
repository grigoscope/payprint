package chain

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

// goldenChannel/goldenHex were produced by the contract's own
// prepare_commitment(10000000) on testnet for this channel (stage-0 run,
// deploy tx 32f9a736...2017). CommitmentBytes must stay byte-identical.
const (
	goldenChannel = "CB3XAXVFDQOZVB7AOOAKPGFHM4FIP6ROOLANY76ZXXP3CISPZHFSITEI"
	goldenAmount  = 10_000_000
	goldenHex     = "0000001100000001000000040000000f00000006616d6f756e7400000000000a000000000000000000000000009896800000000f000000076368616e6e656c00000000120000000177705ea51c1d9a87e07380a798a7670a87fa2e72c0dc7fd9bddfb1224fc9cb240000000f00000006646f6d61696e00000000000f000000086368616e636d6d740000000f000000076e6574776f726b000000000d00000020cee0302d59844d32bdca915c8203dd44b33fbb7edc19051ea37abedf28ecd472"
)

func testnetID() [32]byte { return sha256.Sum256([]byte(TestnetPassphrase)) }

func TestCommitmentBytesMatchesContract(t *testing.T) {
	got, err := CommitmentBytes(testnetID(), goldenChannel, goldenAmount)
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(got) != goldenHex {
		t.Fatalf("commitment bytes changed:\n got  %x\n want %s", got, goldenHex)
	}
}

func TestCommitmentRejectsNegative(t *testing.T) {
	if _, err := CommitmentBytes(testnetID(), goldenChannel, -1); err == nil {
		t.Fatal("want error for negative amount")
	}
}

func TestSignVerify(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	otherPub, _, _ := ed25519.GenerateKey(rand.Reader)
	const otherChannel = "CDLZFC3SYJYDZT7K67VZ75HPJVIEUVNIXF47ZG2FB2RMQQVU2HHGCYSC"
	sig, err := SignCommitment(priv, testnetID(), goldenChannel, 500)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyCommitment(pub, testnetID(), goldenChannel, 500, sig); err != nil {
		t.Fatalf("valid sig rejected: %v", err)
	}
	cases := map[string]error{
		"other amount":  VerifyCommitment(pub, testnetID(), goldenChannel, 501, sig),
		"other channel": VerifyCommitment(pub, testnetID(), otherChannel, 500, sig),
		"other key":     VerifyCommitment(otherPub, testnetID(), goldenChannel, 500, sig),
		"other network": VerifyCommitment(pub, sha256.Sum256([]byte("Public Global Stellar Network ; September 2015")), goldenChannel, 500, sig),
		"short sig":     VerifyCommitment(pub, testnetID(), goldenChannel, 500, sig[:10]),
	}
	for name, err := range cases {
		if err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestI128RoundTrip(t *testing.T) {
	for _, v := range []int64{0, 1, 10_000_000, 1<<63 - 1} {
		got, err := ScI128ToInt64(I128(v))
		if err != nil || got != v {
			t.Errorf("%d: got %d, %v", v, got, err)
		}
	}
}

func TestNewRefusesMainnet(t *testing.T) {
	if _, err := New(Config{Passphrase: "Public Global Stellar Network ; September 2015"}); err == nil {
		t.Fatal("mainnet passphrase must be refused")
	}
}
