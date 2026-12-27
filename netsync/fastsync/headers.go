// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package fastsync

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/netsync/blockfetch"
	"github.com/btcsuite/btcd/netsync/headerfetch"
	"github.com/btcsuite/btcd/wire/v2"
)

// headerCheck is a message whose headers are to be checked.
type headerCheck struct {
	headerfetch.Check
	headers []*wire.BlockHeader
}

// checkedHeaders is the result. A non-nil err isn't the fault of the peer.
type checkedHeaders struct {
	headerfetch.Checked
	err error
}

// syncHeaders downloads the headers, until enough peers know no better chain. The pure
// core of headerfetch chooses the peers. The headers are checked in the background, so
// that the next ones are on their way meanwhile.
func (p *peerPool) syncHeaders(ctx context.Context) error {
	defer close(p.synced)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	cfg := headerfetch.DefaultConfig()
	cfg.Fixed = len(p.opts.Connect) > 0
	core := headerfetch.New(cfg)

	// The core limits the number of messages that wait, except at the end, when
	// each peer may have sent one.
	checks := make(chan headerCheck, cfg.MaxChecks+p.opts.Peers)
	results := make(chan checkedHeaders)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		p.checkHeaders(ctx, checks, results)
	}()
	defer func() {
		cancel()
		<-stopped
	}()

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	known := make(map[blockfetch.PeerID]bool)
	progress := time.Now()
	for {
		var (
			events  []headerfetch.Event
			headers []*wire.BlockHeader
		)
		select {
		case msg := <-p.headers:
			event, ok := arrivedHeaders(msg)
			if !ok {
				p.disconnect(msg.id, "headers don't form a chain")
				continue
			}
			events, headers = append(events, event), msg.headers
			progress = time.Now()

		case result := <-results:
			if result.err != nil {
				return result.err
			}
			events = append(events, result.Checked)

		case <-p.changed:
			events = p.headerPeers(known)

		case <-ticker.C:
			events = append(p.headerPeers(known), headerfetch.Tick{})
			if time.Since(progress) > noPeersTimeout {
				return ErrNoPeers
			}

		case <-ctx.Done():
			return ctx.Err()
		}
		for _, event := range events {
			for _, effect := range core.Step(time.Now(), event) {
				switch e := effect.(type) {
				case headerfetch.Request:
					p.requestHeaders(e)

				case headerfetch.Check:
					select {
					case checks <- headerCheck{e, headers}:
					case <-ctx.Done():
						return ctx.Err()
					}

				case headerfetch.Disconnect:
					p.disconnect(
						blockfetch.PeerID(e.Peer), e.Reason,
					)

				case headerfetch.Done:
					p.logFastest(core)
					return nil
				}
			}
		}
	}
}

// arrivedHeaders returns the event for a message, or false if its headers don't follow
// each other.
func arrivedHeaders(msg headersMsg) (headerfetch.Arrived, bool) {
	event := headerfetch.Arrived{
		Peer: headerfetch.PeerID(msg.id), Count: len(msg.headers),
	}
	for i, header := range msg.headers {
		if i == 0 {
			event.Parent = header.PrevBlock
		} else if header.PrevBlock != event.Last {
			return event, false
		}
		event.Last = header.BlockHash()
	}

	return event, true
}

// headerPeers returns events for the peers that have come and gone, and updates the
// known ones.
func (p *peerPool) headerPeers(
	known map[blockfetch.PeerID]bool) []headerfetch.Event {

	p.mu.Lock()
	defer p.mu.Unlock()

	var events []headerfetch.Event
	for id := range known {
		if p.peers[id] == nil {
			delete(known, id)
			events = append(events,
				headerfetch.PeerDown{Peer: headerfetch.PeerID(id)})
		}
	}
	for _, id := range slices.Sorted(maps.Keys(p.peers)) {
		if !known[id] {
			known[id] = true
			events = append(events,
				headerfetch.PeerUp{Peer: headerfetch.PeerID(id)})
		}
	}

	return events
}

func (p *peerPool) requestHeaders(e headerfetch.Request) {
	remote := p.get(blockfetch.PeerID(e.Peer))
	if remote == nil {
		return
	}
	locator, err := p.chain.LatestBlockLocatorByHeader()
	if err != nil {
		return
	}
	if e.After != (chainhash.Hash{}) {
		locator = slices.Insert(locator, 0, &e.After)
	}

	// PushGetHeadersMsg would leave out a request that looks like the last one.
	remote.QueueMessage(&wire.MsgGetHeaders{
		ProtocolVersion:    remote.ProtocolVersion(),
		BlockLocatorHashes: locator,
	}, nil)
}

// checkHeaders adds the headers to the chain, one message after the other.
func (p *peerPool) checkHeaders(ctx context.Context, checks <-chan headerCheck,
	results chan<- checkedHeaders) {

	for {
		var check headerCheck
		select {
		case check = <-checks:
		case <-ctx.Done():
			return
		}
		before, _ := p.chain.BestHeader()
		err := p.chain.add(check.headers)
		after, _ := p.chain.BestHeader()
		result := checkedHeaders{Checked: headerfetch.Checked{
			Check: check.Check, Valid: err == nil,
			Better: before != after,
		}}
		if !errors.As(err, new(blockchain.RuleError)) {
			result.err = err
		}
		select {
		case results <- result:
		case <-ctx.Done():
			return
		}
	}
}

// logFastest says who has sent most of the headers.
func (p *peerPool) logFastest(core *headerfetch.Core) {
	id, took := core.Fastest()
	if remote := p.get(blockfetch.PeerID(id)); remote != nil {
		log.Infof("the fastest node for headers was %s with %v per message",
			remote.Addr(), took.Round(time.Millisecond))
	}
}
