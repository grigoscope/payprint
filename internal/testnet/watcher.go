package testnet

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/grigoscope/payprint/internal/chain"
	"github.com/grigoscope/payprint/internal/store"
)

// CloseHandler receives close_start notifications.
type CloseHandler interface {
	WatchedChannels(ctx context.Context) ([]string, error)
	OnPayerCloseStart(ctx context.Context, channelID string, ledger, effectiveLedger uint32, tx string) error
}

// Watcher polls getEvents for the payer's close_start on open channels.
type Watcher struct {
	c        *chain.Client
	st       *store.Store
	h        CloseHandler
	log      *slog.Logger
	interval time.Duration
}

const kvCursor = "watch_next_ledger"

// NewWatcher builds a watcher polling every interval.
func NewWatcher(c *chain.Client, st *store.Store, h CloseHandler, interval time.Duration, log *slog.Logger) *Watcher {
	return &Watcher{c: c, st: st, h: h, log: log, interval: interval}
}

// Run polls until ctx is done. The next ledger to scan is persisted, so a
// restart resumes where it stopped (within the RPC's event retention).
func (w *Watcher) Run(ctx context.Context) {
	t := time.NewTicker(w.interval)
	defer t.Stop()
	for {
		if err := w.Poll(ctx); err != nil && !errors.Is(err, context.Canceled) {
			w.log.Warn("close watcher poll failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Poll scans new ledgers once.
func (w *Watcher) Poll(ctx context.Context) error {
	oldest, latest, err := w.c.LedgerRange(ctx)
	if err != nil {
		return err
	}
	next := latest
	if v, err := w.st.GetKV(ctx, kvCursor); err == nil {
		if n, err := strconv.ParseUint(v, 10, 32); err == nil {
			next = uint32(n)
		}
	}
	if next < oldest {
		w.log.Warn("event retention gap; resuming from oldest available ledger", "wanted", next, "oldest", oldest)
		next = oldest
	}
	if next > latest {
		return nil // nothing new
	}
	channels, err := w.h.WatchedChannels(ctx)
	if err != nil {
		return err
	}
	scannedTo := latest
	for i := 0; i < len(channels); i += 25 {
		page, err := w.c.ChannelEvents(ctx, next, channels[i:min(i+25, len(channels))])
		if err != nil {
			return err
		}
		scannedTo = min(scannedTo, page.LatestLedger)
		for _, e := range page.Events {
			// close_start sets an effective ledger in the future; the
			// operator's own close is effective immediately.
			if e.Name != "close" || e.EffectiveAtLedger <= e.Ledger {
				continue
			}
			if err := w.h.OnPayerCloseStart(ctx, e.ContractID, e.Ledger, e.EffectiveAtLedger, e.TxHash); err != nil {
				return err
			}
		}
	}
	return w.st.SetKV(ctx, kvCursor, strconv.FormatUint(uint64(scannedTo)+1, 10))
}
