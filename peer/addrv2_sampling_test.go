package peer_test

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire/v2"
)

// TestAddrV2SamplingPreservesDistinctEntries checks that sampling does
// not manufacture duplicate addresses or mutate the caller's candidate list.
func TestAddrV2SamplingPreservesDistinctEntries(t *testing.T) {
	file, err := os.Open("testdata/addrv2-lean-vectors.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	scanner := bufio.NewScanner(file)
	rows := 0
	for scanner.Scan() {
		var vector struct {
			Kind     string `json:"kind"`
			Size     int    `json:"size"`
			Count    int    `json:"count"`
			Distinct bool   `json:"distinct"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &vector); err != nil {
			t.Fatal(err)
		}
		if vector.Kind != "sample" || !vector.Distinct || vector.Size < 0 {
			t.Fatalf("invalid sample vector: %+v", vector)
		}
		size := vector.Size
		rows++
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			input := make([]*wire.NetAddressV2, size)
			original := make([]*wire.NetAddressV2, size)
			membership := make(map[*wire.NetAddressV2]bool, size)
			for i := range input {
				ip := []byte{10, 0, 0, 0}
				binary.BigEndian.PutUint32(ip, uint32(i+1))
				input[i] = wire.NetAddressV2FromBytes(time.Unix(0, 0), 0, ip, 8333)
				original[i] = input[i]
				membership[input[i]] = true
			}
			p := peer.NewInboundPeer(&peer.Config{})
			got, err := p.PushAddrV2Msg(input)
			if err != nil {
				t.Fatal(err)
			}
			if want := vector.Count; len(got) != want {
				t.Fatalf("returned %d entries, want %d", len(got), want)
			}
			seen := make(map[*wire.NetAddressV2]bool, len(got))
			for _, address := range got {
				if !membership[address] {
					t.Fatal("returned address outside candidate list")
				}
				if seen[address] {
					t.Fatalf("sampling manufactured duplicate address from %d distinct candidates", size)
				}
				seen[address] = true
			}
			for i := range input {
				if input[i] != original[i] {
					t.Fatalf("modified caller entry %d", i)
				}
			}
		})
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if rows != 8 {
		t.Fatalf("replayed %d rows, want 8 Lean-generated boundary cases", rows)
	}

}
