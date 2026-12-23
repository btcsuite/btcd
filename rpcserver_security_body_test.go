package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

type rpcBodyReader struct {
	remaining int64
	read      int64
}

func (r *rpcBodyReader) Read(p []byte) (int, error) {
	if r.remaining == 0 {
		return 0, io.EOF
	}
	n := int64(len(p))
	if n > r.remaining {
		n = r.remaining
	}
	for i := range p[:n] {
		p[i] = ' '
	}
	r.remaining -= n
	r.read += n
	return int(n), nil
}

// TestRPCRequestBodyBound keeps authenticated callers from making the RPC
// server read an unbounded JSON request body.
func TestRPCRequestBodyBound(t *testing.T) {
	const requestLimit = 32 << 20
	for _, tc := range []struct {
		name          string
		isAdmin       bool
		contentLength int64
	}{
		{name: "limited-chunked", contentLength: -1},
		{name: "admin-known-length", isAdmin: true,
			contentLength: requestLimit + (1 << 20)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &rpcBodyReader{remaining: requestLimit + (1 << 20)}
			request := httptest.NewRequest(http.MethodPost, "/", body)
			request.ContentLength = tc.contentLength
			response := httptest.NewRecorder()

			server := &rpcServer{}
			server.jsonRPCRead(response, request, tc.isAdmin)
			require.Equal(t, http.StatusRequestEntityTooLarge,
				response.Code)
			require.LessOrEqual(t, body.read,
				int64(requestLimit+1))
		})
	}
}
