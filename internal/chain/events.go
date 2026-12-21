package chain

import (
	"context"
	"fmt"

	protocol "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/xdr"
)

// ChannelEvent is a decoded one-way-channel event (see contracts/channel/src/event.rs).
type ChannelEvent struct {
	ID         string
	ContractID string
	Ledger     uint32
	TxHash     string
	Name       string // "open", "close", "withdraw", "refund"
	// EffectiveAtLedger is set for "close": the ledger from which the funder
	// may call refund. Equal to Ledger for an immediate close.
	EffectiveAtLedger uint32
	Amount            int64 // withdraw / refund amount
}

// EventPage is the result of one ChannelEvents call.
type EventPage struct {
	Events       []ChannelEvent
	LatestLedger uint32
	OldestLedger uint32
}

// ChannelEvents returns contract events of the given channels from
// startLedger up to the RPC's latest ledger. At most 25 channels per call
// (RPC limits: 5 filters x 5 contract ids).
func (c *Client) ChannelEvents(ctx context.Context, startLedger uint32, channels []string) (EventPage, error) {
	const perFilter = protocol.MaxContractIDsLimit
	if len(channels) == 0 {
		return EventPage{}, nil
	}
	if len(channels) > perFilter*protocol.MaxFiltersLimit {
		return EventPage{}, fmt.Errorf("at most %d channels per call", perFilter*protocol.MaxFiltersLimit)
	}
	var filters []protocol.EventFilter
	for i := 0; i < len(channels); i += perFilter {
		end := min(i+perFilter, len(channels))
		filters = append(filters, protocol.EventFilter{
			EventType:   protocol.EventTypeSet{protocol.EventTypeContract: nil},
			ContractIDs: channels[i:end],
		})
	}
	var page EventPage
	req := protocol.GetEventsRequest{StartLedger: startLedger, Filters: filters, Pagination: &protocol.PaginationOptions{Limit: 200}}
	for {
		resp, err := c.rpc.GetEvents(ctx, req)
		if err != nil {
			return page, fmt.Errorf("getEvents: %w", err)
		}
		page.LatestLedger, page.OldestLedger = resp.LatestLedger, resp.OldestLedger
		for _, e := range resp.Events {
			ce, ok := decodeChannelEvent(e)
			if ok {
				page.Events = append(page.Events, ce)
			}
		}
		if len(resp.Events) < int(req.Pagination.Limit) || resp.Cursor == "" {
			return page, nil
		}
		cur, err := protocol.ParseCursor(resp.Cursor)
		if err != nil {
			return page, err
		}
		req = protocol.GetEventsRequest{Filters: filters, Pagination: &protocol.PaginationOptions{Cursor: &cur, Limit: 200}}
	}
}

func decodeChannelEvent(e protocol.EventInfo) (ChannelEvent, bool) {
	if len(e.TopicXDR) == 0 {
		return ChannelEvent{}, false
	}
	var topic xdr.ScVal
	if xdr.SafeUnmarshalBase64(e.TopicXDR[0], &topic) != nil {
		return ChannelEvent{}, false
	}
	sym, ok := topic.GetSym()
	if !ok {
		return ChannelEvent{}, false
	}
	out := ChannelEvent{ID: e.ID, ContractID: e.ContractID, Ledger: uint32(e.Ledger), TxHash: e.TransactionHash, Name: string(sym)}
	var val xdr.ScVal
	if xdr.SafeUnmarshalBase64(e.ValueXDR, &val) == nil {
		if v, ok := mapField(val, "effective_at_ledger"); ok {
			if u, ok := v.GetU32(); ok {
				out.EffectiveAtLedger = uint32(u)
			}
		}
		if v, ok := mapField(val, "amount"); ok {
			out.Amount, _ = ScI128ToInt64(v)
		}
	}
	return out, true
}

// mapField reads a field from a map-shaped event body. A body that is not a
// map (single-field data format) is returned as is.
func mapField(v xdr.ScVal, key string) (xdr.ScVal, bool) {
	m, ok := v.GetMap()
	if !ok || m == nil {
		return v, v.Type != xdr.ScValTypeScvMap
	}
	for _, e := range *m {
		if s, ok := e.Key.GetSym(); ok && string(s) == key {
			return e.Val, true
		}
	}
	return xdr.ScVal{}, false
}
