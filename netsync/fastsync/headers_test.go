// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package fastsync

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestArrivedHeaders checks that only headers in a chain are accepted.
func TestArrivedHeaders(t *testing.T) {
	var headers []*wire.BlockHeader
	for _, block := range testChain(t)[:5] {
		headers = append(headers, &block.Header)
	}
	event, ok := arrivedHeaders(headersMsg{7, headers})
	require.True(t, ok)
	require.EqualValues(t, 7, event.Peer)
	require.Equal(t, 5, event.Count)
	require.Equal(t, *chaincfg.RegressionNetParams.GenesisHash, event.Parent)
	require.Equal(t, headers[4].BlockHash(), event.Last)

	event, ok = arrivedHeaders(headersMsg{7, nil})
	require.True(t, ok)
	require.Zero(t, event.Count)

	headers[2], headers[3] = headers[3], headers[2]
	_, ok = arrivedHeaders(headersMsg{7, headers})
	require.False(t, ok)
}

// TestAddHeaders checks that the headers before a bad one are stored.
func TestAddHeaders(t *testing.T) {
	var headers []*wire.BlockHeader
	for _, block := range testChain(t)[:5] {
		headers = append(headers, &block.Header)
	}
	opts := &Config{Params: &chaincfg.RegressionNetParams, Dir: t.TempDir()}
	chain, err := openHeaders(opts)
	require.NoError(t, err)
	bad := *headers[3]
	bad.Bits--
	require.Error(t, chain.add([]*wire.BlockHeader{
		headers[0], headers[1], headers[2], &bad, headers[4],
	}))
	require.NoError(t, chain.add(headers[:3]))
	require.NoError(t, chain.Close())

	info, err := os.Stat(filepath.Join(opts.Dir, "headers"))
	require.NoError(t, err)
	require.EqualValues(t, 3*wire.MaxBlockHeaderPayload, info.Size())
	chain, err = openHeaders(opts)
	require.NoError(t, err)
	hash, height := chain.BestHeader()
	require.EqualValues(t, 3, height)
	require.Equal(t, headers[2].BlockHash(), hash)
	require.NoError(t, chain.Close())
}
