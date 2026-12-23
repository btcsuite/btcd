package v2transport

import (
	"io"
	"testing"
)

var benchmarkReceiveResult []byte

// benchmarkReadWriter reads from a fixed byte slice without allocating.
type benchmarkReadWriter struct {
	data   []byte
	offset int
}

// Read implements io.Reader.
func (r *benchmarkReadWriter) Read(p []byte) (int, error) {
	if r.offset == len(r.data) {
		return 0, io.EOF
	}

	n := copy(p, r.data[r.offset:])
	r.offset += n

	return n, nil
}

// Write implements io.Writer.
func (r *benchmarkReadWriter) Write(p []byte) (int, error) {
	return len(p), nil
}

func BenchmarkReceiveDeclared8MiB(b *testing.B) {
	const receiveSize = 8*1024*1024 + headerLen +
		chachapoly1305Expansion

	tests := []struct {
		name      string
		received  int
		wantError error
	}{
		{
			name:      "received_0B",
			wantError: io.EOF,
		},
		{
			name:      "received_1KiB",
			received:  1024,
			wantError: io.EOF,
		},
		{
			name:      "received_64KiB",
			received:  64 * 1024,
			wantError: io.EOF,
		},
		{
			name:      "received_1MiB",
			received:  1024 * 1024,
			wantError: io.EOF,
		},
		{
			name:     "received_complete",
			received: receiveSize,
		},
	}

	for _, test := range tests {
		b.Run(test.name, func(b *testing.B) {
			rw := &benchmarkReadWriter{
				data: make([]byte, test.received),
			}
			peer := NewPeer()
			peer.UseReadWriter(rw)

			_, _, err := peer.Receive(receiveSize)
			if err != test.wantError {
				b.Fatalf("unexpected receive error: got %v, want %v", err,
					test.wantError)
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rw.offset = 0
				benchmarkReceiveResult, _, _ = peer.Receive(receiveSize)
			}
		})
	}
}
