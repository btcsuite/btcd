package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestJSONRPCReadSetsContentLength asserts that an HTTP RPC reply declares its
// length, for single and batched requests.
func TestJSONRPCReadSetsContentLength(t *testing.T) {
	s := &rpcServer{statusLines: make(map[int]string)}
	server := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			s.jsonRPCRead(w, r, true)
		}))
	defer server.Close()

	requests := map[string]string{
		"single": `{"jsonrpc":"1.0","id":1,"method":"nosuch","params":[]}`,
		"batch": `[{"jsonrpc":"2.0","id":1,"method":"nosuch","params":[]},` +
			`{"jsonrpc":"2.0","id":2,"method":"nosuch","params":[]}]`,
	}
	for name, request := range requests {
		t.Run(name, func(t *testing.T) {
			resp, err := http.Post(server.URL, "application/json",
				strings.NewReader(request))
			require.NoError(t, err)
			defer resp.Body.Close()

			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.NotEmpty(t, body)
			require.Equal(t, int64(len(body)), resp.ContentLength)
		})
	}
}
