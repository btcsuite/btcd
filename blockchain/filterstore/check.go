// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package filterstore

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/btcsuite/btcd/chainhash/v2"
)

// Check reads all of the store and compares it with the hashes of a chain. Every
// block must have a filter with the right hash, and the filter headers must follow
// from these hashes. Nothing is changed, not even a wrong header that Settle would
// correct. Whether the filters are those of the blocks is not checked.
func (s *Store) Check(chain []chainhash.Hash, workers int) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return errClosed
	}

	records := make([]record, 0, len(chain))
	var header chainhash.Hash
	err := s.eachRecord(0, func(height int32, b []byte) (bool, error) {
		if int(height) == len(chain) {
			return false, nil
		}
		r, ok := parseRecord(b)
		if !ok || r.Block != chain[height] {
			return false, nil
		}
		header = nextHeader(&r.FilterHash, &header)
		if r.Header != header {
			return false, fmt.Errorf("%w: wrong filter header at "+
				"height %d", ErrCorrupt, height)
		}
		records = append(records, r)

		return true, nil
	})
	if err != nil {
		return err
	}
	if len(records) < len(chain) {
		return fmt.Errorf("the store has no filter for block %v at height "+
			"%d", chain[len(records)], len(records))
	}

	var (
		wg   sync.WaitGroup
		next atomic.Int64
		errs = make([]error, workers)
	)
	for w := range workers {
		wg.Go(func() {
			var buf []byte
			for {
				i := next.Add(1) - 1
				if i >= int64(len(records)) {
					return
				}
				r := &records[i]
				buf = slices.Grow(buf[:0], int(r.size))[:r.size]
				_, err := s.data.ReadAt(buf, r.off)
				if err != nil && !errors.Is(err, io.EOF) {
					errs[w] = err
					return
				}
				if checksum(buf) != r.sum ||
					chainhash.DoubleHashH(buf) != r.FilterHash {

					errs[w] = wrongFilter(r)
					return
				}
			}
		})
	}
	wg.Wait()

	return errors.Join(errs...)
}
