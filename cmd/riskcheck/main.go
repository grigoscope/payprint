// Command riskcheck is the stage-0 feasibility check against Stellar testnet.
//
// It deploys a one-way-channel, signs cumulative commitments in Go, checks
// them against the contract's own prepare_commitment, closes the channel and
// verifies that the recipient got the committed amount and the funder the rest.
//
// All accounts and keys are fresh testnet throwaways. No secret is printed.
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/stellar/go-stellar-sdk/keypair"

	"github.com/grigoscope/payprint/internal/chain"
)

func main() {
	wasmPath := flag.String("wasm", "contracts/channel.wasm", "path to channel.wasm")
	rpcURL := flag.String("rpc", chain.TestnetRPCURL, "testnet RPC URL")
	flag.Parse()
	log.SetFlags(0)
	if err := run(*wasmPath, *rpcURL); err != nil {
		log.Fatalf("FAIL: %v", err)
	}
	log.Println("PASS")
}

const (
	deposit       = 100_000_000 // 10 XLM
	waitLedgers   = 120
	stepPerLayer  = 10_000_000 // 1 XLM per commitment step
	paidLayers    = 3
	explorerTxURL = "https://stellar.expert/explorer/testnet/tx/"
)

func run(wasmPath, rpcURL string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	wasm, err := os.ReadFile(wasmPath)
	if err != nil {
		return err
	}
	c, err := chain.New(chain.Config{RPCURL: rpcURL})
	if err != nil {
		return err
	}
	token, err := c.NativeTokenID()
	if err != nil {
		return err
	}
	funder := keypair.MustRandom()
	recipient := keypair.MustRandom()
	log.Printf("funder    %s", funder.Address())
	log.Printf("recipient %s", recipient.Address())
	for _, kp := range []*keypair.Full{funder, recipient} {
		if err := c.Fund(ctx, kp.Address()); err != nil {
			return err
		}
	}
	log.Printf("funded both accounts via friendbot; native SAC %s", token)

	wasmHash, up, err := c.UploadWasm(ctx, funder, wasm)
	if err != nil {
		return fmt.Errorf("upload wasm: %w", err)
	}
	log.Printf("upload wasm %x tx %s", wasmHash, up.Hash)

	ckPub, ckPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	var ck [32]byte
	copy(ck[:], ckPub)
	channel, dep, err := c.DeployChannel(ctx, funder, chain.ChannelParams{
		WasmHash: wasmHash, Token: token, From: funder.Address(), CommitmentKey: ck,
		To: recipient.Address(), Amount: deposit, RefundWaitingPeriod: waitLedgers,
	})
	if err != nil {
		return fmt.Errorf("deploy channel: %w", err)
	}
	log.Printf("channel %s deploy tx %s", channel, dep.Hash)

	if bal, err := c.ReadI128(ctx, funder.Address(), channel, "balance"); err != nil || bal != deposit {
		return fmt.Errorf("channel balance after open = %d, %v; want %d", bal, err, deposit)
	}

	// Cumulative commitments: 1, 2, 3 XLM. Each must byte-match the contract.
	var lastAmount int64
	var lastSig []byte
	for i := 1; i <= paidLayers; i++ {
		amount := int64(i * stepPerLayer)
		local, err := chain.CommitmentBytes(c.NetworkID(), channel, amount)
		if err != nil {
			return err
		}
		remote, err := c.PrepareCommitment(ctx, funder.Address(), channel, amount)
		if err != nil {
			return fmt.Errorf("prepare_commitment: %w", err)
		}
		if !bytes.Equal(local, remote) {
			return fmt.Errorf("commitment mismatch for %d:\n local  %x\n remote %x", amount, local, remote)
		}
		sig := ed25519.Sign(ckPriv, local)
		if err := chain.VerifyCommitment(ckPub, c.NetworkID(), channel, amount, sig); err != nil {
			return err
		}
		log.Printf("commitment #%d cumulative=%d bytes match prepare_commitment, sig verified locally", i, amount)
		lastAmount, lastSig = amount, sig
	}

	// Negative: the last signature must not authorize a larger amount.
	if _, err := c.Close(ctx, recipient, channel, lastAmount+1, lastSig); err == nil {
		return errors.New("close with forged amount unexpectedly succeeded")
	} else {
		var se *chain.SimulationError
		if !errors.As(err, &se) {
			return fmt.Errorf("forged close failed for an unexpected reason: %w", err)
		}
		log.Printf("forged close (amount+1) rejected by contract in simulation, as expected")
	}

	recBefore, err := c.Balance(ctx, funder.Address(), token, recipient.Address())
	if err != nil {
		return err
	}
	funBefore, err := c.Balance(ctx, funder.Address(), token, funder.Address())
	if err != nil {
		return err
	}
	cl, err := c.Close(ctx, recipient, channel, lastAmount, lastSig)
	if err != nil {
		return fmt.Errorf("close: %w", err)
	}
	log.Printf("close tx %s (fee %d stroops)", cl.Hash, cl.FeeCharged)

	recAfter, err := c.Balance(ctx, funder.Address(), token, recipient.Address())
	if err != nil {
		return err
	}
	funAfter, err := c.Balance(ctx, funder.Address(), token, funder.Address())
	if err != nil {
		return err
	}
	chBal, err := c.ReadI128(ctx, funder.Address(), channel, "balance")
	if err != nil {
		return err
	}
	withdrawn, err := c.ReadI128(ctx, funder.Address(), channel, "withdrawn")
	if err != nil {
		return err
	}
	recGot := recAfter - recBefore + cl.FeeCharged
	funGot := funAfter - funBefore
	log.Printf("recipient +%d (net of fee), funder +%d, channel balance %d, withdrawn %d", recGot, funGot, chBal, withdrawn)
	if recGot != lastAmount {
		return fmt.Errorf("recipient got %d, want %d", recGot, lastAmount)
	}
	if funGot != deposit-lastAmount {
		return fmt.Errorf("funder refund %d, want %d", funGot, deposit-lastAmount)
	}
	if chBal != 0 || withdrawn != lastAmount {
		return fmt.Errorf("channel state balance=%d withdrawn=%d", chBal, withdrawn)
	}
	log.Println("explorer:")
	for _, h := range []string{up.Hash, dep.Hash, cl.Hash} {
		log.Printf("  %s%s", explorerTxURL, h)
	}
	log.Printf("  https://stellar.expert/explorer/testnet/contract/%s", channel)
	return nil
}
