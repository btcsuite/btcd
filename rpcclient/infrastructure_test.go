package rpcclient

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// postRoundTripFunc adapts a function to implement http.RoundTripper.
type postRoundTripFunc func(*http.Request) (*http.Response, error)

// RoundTrip invokes the wrapped test transport function.
func (f postRoundTripFunc) RoundTrip(
	req *http.Request) (*http.Response, error) {

	return f(req)
}

// cancelOnReadBody is a test response body that blocks reads until context
// cancellation is observed.
type cancelOnReadBody struct {
	// ctx is the request context that drives cancellation.
	ctx context.Context
	// readStarted is closed when the first read call starts.
	readStarted chan struct{}
	// stage names the part of the request flow waiting on cancellation.
	stage string
}

// Read blocks until the request context is canceled, then returns that error.
func (b *cancelOnReadBody) Read(_ []byte) (int, error) {
	select {
	case <-b.readStarted:
	default:
		close(b.readStarted)
	}

	return 0, waitForRequestContextCancellation(b.ctx, b.stage)
}

// Close implements io.Closer for the test body.
func (b *cancelOnReadBody) Close() error {
	return nil
}

// newPostModeTestClient builds a minimal HTTP POST-mode client for transport
// behavior tests.
func newPostModeTestClient(rt http.RoundTripper) *Client {
	return &Client{
		config: &ConnConfig{
			Host:         "127.0.0.1:8332",
			User:         "user",
			Pass:         "pass",
			DisableTLS:   true,
			HTTPPostMode: true,
		},
		httpClient: &http.Client{
			Transport: rt,
		},
	}
}

// newPostTestRequest creates a minimal JSON-RPC request used by POST handler
// tests.
func newPostTestRequest() *jsonRequest {
	body := `{"jsonrpc":"1.0","id":1,"method":"getblockcount","params":[]}`

	return &jsonRequest{
		id:             1,
		method:         "getblockcount",
		marshalledJSON: []byte(body),
		responseChan:   make(chan *Response, 1),
	}
}

// waitForRequestContextCancellation bounds shutdown waits so a missing request
// context propagation becomes a symptomatic test failure instead of a hang.
func waitForRequestContextCancellation(
	ctx context.Context, stage string) error {

	select {
	case <-ctx.Done():
		return ctx.Err()

	case <-time.After(100 * time.Millisecond):
		return fmt.Errorf("request context was not canceled during %s",
			stage)
	}
}

// sendPostShutdownScenario describes one shutdown path that should fail if the
// request stops honoring shutdown cancellation.
type sendPostShutdownScenario struct {
	// name is the subtest name for the shutdown path.
	name string

	// tries is the retry count passed to the POST send helper under test.
	tries int

	// newClient builds a POST-mode client whose transport triggers the
	// shutdown path for this scenario.
	newClient func(context.CancelCauseFunc, *int32) *Client

	// wantAttempts is the expected number of transport attempts before the
	// scenario terminates.
	wantAttempts int32

	// wantErrContains is an optional substring that must appear in the raw
	// helper error for this scenario.
	wantErrContains string
}

// sendPostShutdownScenarios enumerates the shutdown-triggered regression
// scenarios shared by the helper-level and wrapper-level POST tests.
var sendPostShutdownScenarios = []sendPostShutdownScenario{
	{
		name:  "during_retry_backoff",
		tries: 2,
		newClient: func(cancel context.CancelCauseFunc,
			attempts *int32) *Client {

			return newPostModeTestClient(postRoundTripFunc(
				func(*http.Request) (*http.Response, error) {
					if atomic.AddInt32(attempts, 1) == 1 {
						cancel(ErrClientShutdown)
					}

					return nil, errors.New(
						"transient transport error",
					)
				},
			))
		},
		wantAttempts: 1,
	},
	{
		name:  "on_final_retry",
		tries: 2,
		newClient: func(cancel context.CancelCauseFunc,
			attempts *int32) *Client {

			return newPostModeTestClient(postRoundTripFunc(
				func(req *http.Request) (*http.Response, error) {
					current := atomic.AddInt32(attempts, 1)
					if current == 1 {
						return nil, errors.New(
							"transient transport error",
						)
					}

					// This keeps the case tied to request-context
					// propagation instead of injecting context.Canceled
					// directly from the fake transport.
					cancel(ErrClientShutdown)
					return nil, waitForRequestContextCancellation(
						req.Context(), "final retry",
					)
				},
			))
		},
		wantAttempts: 2,
	},
	{
		name:  "during_body_read",
		tries: 1,
		newClient: func(cancel context.CancelCauseFunc,
			attempts *int32) *Client {

			readStarted := make(chan struct{})
			go func() {
				<-readStarted
				cancel(ErrClientShutdown)
			}()

			return newPostModeTestClient(postRoundTripFunc(
				func(req *http.Request) (*http.Response, error) {
					atomic.AddInt32(attempts, 1)

					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body: &cancelOnReadBody{
							ctx:         req.Context(),
							readStarted: readStarted,
							stage:       "body read",
						},
					}, nil
				},
			))
		},
		wantAttempts:    1,
		wantErrContains: "error reading json reply",
	},
}

// TestParseAddressString checks different variation of supported and
// unsupported addresses.
func TestParseAddressString(t *testing.T) {
	t.Parallel()

	// Using localhost only to avoid network calls.
	testCases := []struct {
		name          string
		addressString string
		expNetwork    string
		expAddress    string
		expErrStr     string
	}{
		{
			name:          "localhost",
			addressString: "localhost",
			expNetwork:    "tcp",
			expAddress:    "127.0.0.1:0",
		},
		{
			name:          "localhost ip",
			addressString: "127.0.0.1",
			expNetwork:    "tcp",
			expAddress:    "127.0.0.1:0",
		},
		{
			name:          "localhost ipv6",
			addressString: "::1",
			expNetwork:    "tcp",
			expAddress:    "[::1]:0",
		},
		{
			name:          "localhost and port",
			addressString: "localhost:80",
			expNetwork:    "tcp",
			expAddress:    "127.0.0.1:80",
		},
		{
			name:          "localhost ipv6 and port",
			addressString: "[::1]:80",
			expNetwork:    "tcp",
			expAddress:    "[::1]:80",
		},
		{
			name:          "colon and port",
			addressString: ":80",
			expNetwork:    "tcp",
			expAddress:    ":80",
		},
		{
			name:          "colon only",
			addressString: ":",
			expNetwork:    "tcp",
			expAddress:    ":0",
		},
		{
			name:          "localhost and path",
			addressString: "localhost/path",
			expNetwork:    "tcp",
			expAddress:    "127.0.0.1:0",
		},
		{
			name:          "localhost port and path",
			addressString: "localhost:80/path",
			expNetwork:    "tcp",
			expAddress:    "127.0.0.1:80",
		},
		{
			name:          "unix prefix",
			addressString: "unix://the/rest/of/the/path",
			expNetwork:    "unix",
			expAddress:    "the/rest/of/the/path",
		},
		{
			name:          "unix prefix",
			addressString: "unixpacket://the/rest/of/the/path",
			expNetwork:    "unixpacket",
			expAddress:    "the/rest/of/the/path",
		},
		{
			name:          "error http prefix",
			addressString: "http://localhost:1010",
			expErrStr:     "unsupported protocol in address",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			addr, err := ParseAddressString(tc.addressString)
			if tc.expErrStr != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.expErrStr)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.expNetwork, addr.Network())
				require.Equal(t, tc.expAddress, addr.String())
			}
		})
	}
}

// TestSendPostRequestWithRetrySuccess ensures that
// sendPostRequestWithRetry returns a decoded result and no error on
// a successful response.
func TestSendPostRequestWithRetrySuccess(t *testing.T) {
	client := newPostModeTestClient(postRoundTripFunc(
		func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body: io.NopCloser(strings.NewReader(
					`{"result":1,"error":null,"id":1}`,
				)),
			}, nil
		},
	))
	jReq := newPostTestRequest()

	result, err := sendPostRequestWithRetry(
		context.Background(), jReq, 1, client.httpClient,
		client.config, client.httpURL, false,
	)
	require.NoError(t, err)
	require.Equal(t, []byte("1"), result)
}

// TestSendPostRequestWithRetryShutdown keeps the shutdown regression cases in
// one table while preserving a distinct symptomatic failure for each path.
func TestSendPostRequestWithRetryShutdown(t *testing.T) {
	for _, tc := range sendPostShutdownScenarios {
		t.Run(tc.name, func(t *testing.T) {
			var attempts int32
			ctx, cancel := context.WithCancelCause(context.Background())
			client := tc.newClient(cancel, &attempts)
			jReq := newPostTestRequest()

			result, err := sendPostRequestWithRetry(
				ctx, jReq, tc.tries, client.httpClient,
				client.config, client.httpURL, false,
			)
			require.Nil(t, result)
			require.ErrorIs(t, err, context.Canceled)
			if tc.wantErrContains != "" {
				require.ErrorContains(t, err, tc.wantErrContains)
			}
			require.EqualValues(t, tc.wantAttempts,
				atomic.LoadInt32(&attempts))
		})
	}
}

// TestHTTPPostShutdownInterruptsPendingRequest ensures that a client operating
// in HTTP POST mode can interrupt an in-flight request during shutdown.
func TestHTTPPostShutdownInterruptsPendingRequest(t *testing.T) {
	t.Parallel()

	// Start a local TCP listener that accepts exactly one HTTP request and
	// then blocks until the client side closes the connection.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	// requestAccepted signals when the test server has accepted the
	// client's connection.
	requestAccepted := make(chan struct{})

	// serverDone signals when the server goroutine has exited.
	serverDone := make(chan struct{})

	// Run a minimum server goroutine. It accepts one connection and drains
	// the request stream without replying so the client request stays in
	// flight.
	go func() {
		defer close(serverDone)

		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() {
			err := conn.Close()
			assert.NoError(t, err)
		}()

		close(requestAccepted)

		_, _ = io.Copy(io.Discard, conn)
	}()

	// Ensure the listener is closed and the server goroutine exits.
	t.Cleanup(func() {
		err := listener.Close()
		require.NoError(t, err)
		<-serverDone
	})

	// Configure a POST-mode client against the local listener.
	connCfg := &ConnConfig{
		Host:         listener.Addr().String(),
		User:         "user",
		Pass:         "pass",
		DisableTLS:   true,
		HTTPPostMode: true,
	}

	// Start the client and register cleanup for idempotent shutdown.
	client, err := New(connCfg, nil)
	require.NoError(t, err)
	t.Cleanup(client.Shutdown)

	// Launch one async request that should remain pending until shutdown.
	future := client.GetBlockCountAsync()

	// Ensure the server sees the request before we initiate shutdown.
	select {
	case <-requestAccepted:

	case <-time.After(2 * time.Second):
		t.Fatalf("server did not accept client connection")
	}

	// The request should remain pending until shutdown is requested.
	select {
	case <-future:
		t.Fatalf("expected request to remain pending until shutdown")

	case <-time.After(100 * time.Millisecond):
	}

	client.Shutdown()

	waitDone := make(chan struct{})
	go func() {
		client.WaitForShutdown()
		close(waitDone)
	}()

	// Wait for shutdown to complete before asserting the final error.
	select {
	case <-waitDone:

	case <-time.After(5 * time.Second):
		t.Fatalf("client shutdown did not complete")
	}

	result, err := future.Receive()
	require.Zero(t, result)
	require.ErrorContains(t, err, ErrClientShutdown.Error())
}

// TestSendPostRequestAndRespondShutdown reuses the helper-level shutdown cases
// to verify the client-facing contract: each one must surface
// ErrClientShutdown on the response channel.
func TestSendPostRequestAndRespondShutdown(t *testing.T) {
	for _, tc := range sendPostShutdownScenarios {
		t.Run(tc.name, func(t *testing.T) {
			var attempts int32
			ctx, cancel := context.WithCancelCause(context.Background())
			client := tc.newClient(cancel, &attempts)
			jReq := newPostTestRequest()

			go client.sendPostRequestAndRespond(ctx, jReq, tc.tries)

			select {
			case resp := <-jReq.responseChan:
				require.ErrorIs(t, resp.err, ErrClientShutdown)
				require.Nil(t, resp.result)
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for response")
			}

			require.EqualValues(t, tc.wantAttempts,
				atomic.LoadInt32(&attempts))
		})
	}
}

// TestHTTPURL pins down the URL strings produced by httpURL for each
// supported host shape. httpURL runs on every RPC and now uses a
// hand-rolled prefix check rather than delegating to ParseAddressString,
// so its output is exercised directly here.
func TestHTTPURL(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name       string
		host       string
		disableTLS bool
		expURL     string
	}{
		{
			name:       "unix socket",
			host:       "unix:///var/run/bitcoin/bitcoin.sock",
			disableTLS: true,
			expURL:     "http://unix",
		},
		{
			name:       "unixpacket socket",
			host:       "unixpacket:///var/run/bitcoin/bitcoin.sock",
			disableTLS: true,
			expURL:     "http://unix",
		},
		{
			name:       "ipv4 literal",
			host:       "127.0.0.1:8332",
			disableTLS: true,
			expURL:     "http://127.0.0.1:8332",
		},
		{
			name:       "ipv6 literal",
			host:       "[::1]:8332",
			disableTLS: true,
			expURL:     "http://[::1]:8332",
		},
		{
			name:       "hostname",
			host:       "localhost:8332",
			disableTLS: true,
			expURL:     "http://localhost:8332",
		},
		{
			name:       "empty host",
			host:       "",
			disableTLS: true,
			expURL:     "http://",
		},
		{
			name:       "tls hostname",
			host:       "bitcoind.example.com:8332",
			disableTLS: false,
			expURL:     "https://bitcoind.example.com:8332",
		},
		{
			name:       "tls unix socket",
			host:       "unix:///var/run/bitcoin/bitcoin.sock",
			disableTLS: false,
			expURL:     "https://unix",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &ConnConfig{
				Host:       tc.host,
				DisableTLS: tc.disableTLS,
			}
			require.Equal(t, tc.expURL, cfg.httpURL())
		})
	}
}

// TestSendPostRequestShutdownPrioritizesFailure ensures shutdown always wins
// when it is already closed before sendPostRequest is called.
func TestSendPostRequestShutdownPrioritizesFailure(t *testing.T) {
	client := &Client{
		sendPostChan: make(chan *jsonRequest, 1),
		shutdown:     make(chan struct{}),
	}

	close(client.shutdown)

	const attempts = 200
	// The old single-select implementation chose randomly when both channels
	// were ready, so repeat enough times to make an accidental enqueue show up.
	for i := 0; i < attempts; i++ {
		jReq := &jsonRequest{
			id:           uint64(i),
			method:       "getblockcount",
			responseChan: make(chan *Response, 1),
		}
		client.sendPostRequest(jReq)

		select {
		case resp := <-jReq.responseChan:
			require.ErrorIs(t, resp.err, ErrClientShutdown)
		default:
			t.Fatalf("request id=%d was not failed immediately",
				jReq.id)
		}

		select {
		case <-client.sendPostChan:
			t.Fatalf("request id=%d was enqueued after shutdown",
				jReq.id)

		case <-time.After(10 * time.Millisecond):
		}
	}
}

// TestBatchSendErrorResolvesQueuedFutures ensures a batch send failure resolves
// all queued futures instead of leaving them blocked.
func TestBatchSendErrorResolvesQueuedFutures(t *testing.T) {
	connCfg := &ConnConfig{
		Host:         "127.0.0.1:8332",
		User:         "user",
		Pass:         "pass",
		DisableTLS:   true,
		HTTPPostMode: true,
	}

	client, err := NewBatch(connCfg)
	require.NoError(t, err)
	t.Cleanup(func() {
		client.Shutdown()
		client.WaitForShutdown()
	})

	client.httpClient.Transport = postRoundTripFunc(
		func(*http.Request) (*http.Response, error) {
			body := io.NopCloser(strings.NewReader("not-json"))

			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       body,
			}, nil
		},
	)

	f1 := client.GetBlockCountAsync()
	f2 := client.GetBlockCountAsync()

	sendErr := client.Send()
	require.Error(t, sendErr)

	assertFutureErr := func(f FutureGetBlockCountResult) {
		t.Helper()

		done := make(chan error, 1)
		// Receive is the blocking caller-facing path. The old bug surfaced here
		// by never resolving the future, so bound it with a timeout.
		go func() {
			_, err := f.Receive()
			done <- err
		}()

		select {
		case err := <-done:
			require.Error(t, err)
			require.EqualError(t, err, sendErr.Error())

		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for queued batch future " +
				"to resolve")
		}
	}

	assertFutureErr(f1)
	assertFutureErr(f2)
}

// TestNewBatchSerializesPostSends ensures a batch client still serializes POST
// sends through a single handler goroutine.
func TestNewBatchSerializesPostSends(t *testing.T) {
	connCfg := &ConnConfig{
		Host:         "127.0.0.1:8332",
		User:         "user",
		Pass:         "pass",
		DisableTLS:   true,
		HTTPPostMode: true,
	}

	client, err := NewBatch(connCfg)
	require.NoError(t, err)
	t.Cleanup(func() {
		client.Shutdown()
		client.WaitForShutdown()
	})

	var active int32
	var maxActive int32
	release := make(chan struct{})

	client.httpClient.Transport = postRoundTripFunc(
		func(*http.Request) (*http.Response, error) {
			current := atomic.AddInt32(&active, 1)
			for {
				prev := atomic.LoadInt32(&maxActive)
				if current <= prev {
					break
				}
				if atomic.CompareAndSwapInt32(
					&maxActive, prev, current,
				) {
					break
				}
			}

			// Hold the request open so the test can observe if
			// a second POST enters the transport concurrently.
			<-release
			atomic.AddInt32(&active, -1)

			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body: io.NopCloser(strings.NewReader(
					`{"result":1,"error":null}`,
				)),
			}, nil
		},
	)

	makeReq := func(id uint64) *jsonRequest {
		return &jsonRequest{
			id:     id,
			method: "getblockcount",
			marshalledJSON: []byte(
				`{"jsonrpc":"1.0","id":1,` +
					`"method":"getblockcount","params":[]}`,
			),
			responseChan: make(chan *Response, 1),
		}
	}

	req1 := makeReq(1)
	req2 := makeReq(2)
	client.sendPostChan <- req1
	client.sendPostChan <- req2

	// Wait until one request is definitely in flight before checking whether
	// a duplicate handler can start a second concurrent POST.
	require.Eventually(t, func() bool {
		return atomic.LoadInt32(&active) >= 1
	}, time.Second, 5*time.Millisecond)

	// Allow any extra send handler goroutines to start a second in-flight
	// request.
	time.Sleep(100 * time.Millisecond)
	observedMax := atomic.LoadInt32(&maxActive)
	close(release)

	for i, req := range []*jsonRequest{req1, req2} {
		select {
		case resp := <-req.responseChan:
			require.NoError(t, resp.err, "request %d failed", i)
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for request %d response", i)
		}
	}

	require.EqualValues(t, 1, observedMax, "POST sends must be serialized")
}

// TestHTTPURLWiring guards the construction-time wiring that copies
// (*ConnConfig).httpURL onto Client.httpURL when HTTPPostMode is set.
// TestHTTPURL covers the method itself; this test catches the case
// where a refactor of New silently drops the assignment, leaving
// Client.httpURL as the zero value.
func TestHTTPURLWiring(t *testing.T) {
	t.Parallel()

	cfg := &ConnConfig{
		Host:         "localhost:8332",
		HTTPPostMode: true,
		DisableTLS:   true,
		User:         "user",
		Pass:         "pass",
	}
	c, err := New(cfg, nil)
	require.NoError(t, err)
	defer c.Shutdown()

	require.Equal(t, "http://localhost:8332", c.httpURL)
}

// TestShouldLogReadError checks which websocket read errors are logged: a
// normal close by the server or a shutdown of the client is not an error worth
// logging, while a dropped connection or any other failure is.
func TestShouldLogReadError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "EOF",
			err:  io.EOF,
			want: false,
		},
		{
			name: "normal close",
			err: &websocket.CloseError{
				Code: websocket.CloseNormalClosure,
			},
			want: false,
		},
		{
			name: "going away",
			err: &websocket.CloseError{
				Code: websocket.CloseGoingAway,
			},
			want: false,
		},
		{
			name: "connection dropped",
			err: &websocket.CloseError{
				Code: websocket.CloseAbnormalClosure,
				Text: io.ErrUnexpectedEOF.Error(),
			},
			want: true,
		},
		{
			name: "other error",
			err:  errors.New("read failed"),
			want: true,
		},
	}

	for _, test := range tests {
		c := &Client{shutdown: make(chan struct{})}
		require.Equal(t, test.want, c.shouldLogReadError(test.err),
			test.name)

		// Nothing is logged once the client is shutting down.
		close(c.shutdown)
		require.False(t, c.shouldLogReadError(test.err), test.name)
	}
}

// dialStalledServer dials a websocket over an in-memory connection to a server
// that runs serve on its end, and returns the dial error. It must be called in
// a synctest bubble, where a dial that never returns makes the bubble deadlock
// and fails the test.
func dialStalledServer(t *testing.T, serve func(net.Conn)) error {
	t.Helper()

	server, client := net.Pipe()
	go func() {
		defer server.Close()

		serve(server)
	}()

	_, err := dial(t.Context(), &ConnConfig{
		Host:       "127.0.0.1:8334",
		Endpoint:   "ws",
		User:       "user",
		Pass:       "pass",
		DisableTLS: true,
		netDialContext: func(context.Context, string, string) (net.Conn,
			error) {

			return client, nil
		},
	})

	return err
}

// TestDialHandshakeTimeout checks that dialing a websocket gives up after the
// timeout when the server never answers the opening handshake.
func TestDialHandshakeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		err := dialStalledServer(t, func(conn net.Conn) {
			_, _ = io.Copy(io.Discard, conn)
		})
		require.Error(t, err)
		require.Equal(t, defaultHTTPTimeout, time.Since(start))
	})
}

// TestDialStalledErrorBody checks that a failed handshake still returns the
// authentication error after the timeout when the body of the error response
// never arrives.
func TestDialStalledErrorBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		err := dialStalledServer(t, func(conn net.Conn) {
			// Read the request, then promise a body that never
			// arrives.
			_, _ = http.ReadRequest(bufio.NewReader(conn))
			_, _ = io.WriteString(conn, "HTTP/1.1 401 Unauthorized"+
				"\r\nContent-Length: 2048\r\n\r\n")
			_, _ = io.Copy(io.Discard, conn)
		})
		require.ErrorIs(t, err, ErrInvalidAuth)
		require.Equal(t, defaultHTTPTimeout, time.Since(start))
	})
}

// TestWSReconnectShutdownDuringDialClosesNewConn verifies that shutting down
// the client while wsReconnectHandler is dialing closes the newly dialed
// connection without invoking OnClientConnected or leaking goroutines.
func TestWSReconnectShutdownDuringDialClosesNewConn(t *testing.T) {
	t.Parallel()

	// Arrange a loopback server that holds the second websocket upgrade
	// until the test calls Shutdown.
	upgrader := websocket.Upgrader{}
	var connCount atomic.Int32
	upgrade2Started := make(chan struct{})
	releaseUpgrade2 := make(chan struct{})
	var releaseOnce sync.Once
	releaseUpgrade := func() {
		releaseOnce.Do(func() {
			close(releaseUpgrade2)
		})
	}
	conn2Closed := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			idx := connCount.Add(1)
			if idx == 2 {
				close(upgrade2Started)
				<-releaseUpgrade2
			}
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			if idx == 2 {
				defer close(conn2Closed)
			}
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		},
	))
	t.Cleanup(func() {
		releaseUpgrade()
		srv.Close()
	})

	var connectedCount atomic.Int32
	conn1Ready := make(chan struct{})
	handlers := &NotificationHandlers{
		OnClientConnected: func() {
			if connectedCount.Add(1) == 1 {
				close(conn1Ready)
			}
		},
	}

	host := strings.TrimPrefix(srv.URL, "http://")
	client, err := New(&ConnConfig{
		Host:         host,
		Endpoint:     "ws",
		User:         "user",
		Pass:         "pass",
		DisableTLS:   true,
		HTTPPostMode: false,
	}, handlers)
	require.NoError(t, err)
	t.Cleanup(func() {
		client.Shutdown()
		releaseUpgrade()
		client.WaitForShutdown()
	})

	select {
	case <-conn1Ready:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "timed out waiting for socket 1 connect")
	}

	// Act: disconnect socket 1, wait for socket 2's dial to reach the
	// server, initiate Shutdown, then release the held upgrade.
	client.Disconnect()

	select {
	case <-upgrade2Started:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "timed out waiting for socket 2 dial")
	}

	client.Shutdown()
	releaseUpgrade()

	// Assert: WaitForShutdown returns cleanly, the newly dialed socket 2
	// is closed by the client, and OnClientConnected never fires again.
	waitDone := make(chan struct{})
	go func() {
		client.WaitForShutdown()
		close(waitDone)
	}()

	select {
	case <-waitDone:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "timed out waiting for client shutdown")
	}

	select {
	case <-conn2Closed:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "expected socket 2 to be closed on shutdown")
	}

	require.Equal(t, int32(1), connectedCount.Load())
}

// TestWSOnClientDisconnectedBeforeReconnect verifies that OnClientDisconnected
// runs after prior socket notification callbacks finish and before automatic
// reconnect dials or activates the replacement connection.
func TestWSOnClientDisconnectedBeforeReconnect(t *testing.T) {
	t.Parallel()

	// Arrange a loopback server that sends one blockconnected notification
	// on socket 1 and tracks when socket 2 connects.
	upgrader := websocket.Upgrader{}
	var connCount atomic.Int32
	conn2Accepted := make(chan struct{})
	var connsMu sync.Mutex
	var serverConns []*websocket.Conn

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			connsMu.Lock()
			serverConns = append(serverConns, conn)
			connsMu.Unlock()

			idx := connCount.Add(1)
			if idx == 1 {
				ntfn := btcjson.NewBlockConnectedNtfn(
					chainhash.Hash{2}.String(), 1, 1000,
				)
				raw, err := btcjson.MarshalCmd(
					btcjson.RpcVersion1, nil, ntfn,
				)
				if err == nil {
					_ = conn.WriteMessage(
						websocket.TextMessage, raw,
					)
				}
			}
			if idx == 2 {
				close(conn2Accepted)
			}

			// Serve JSON-RPC requests on the reconnected socket.
			for {
				_, msg, err := conn.ReadMessage()
				if err != nil {
					return
				}
				if idx < 2 {
					continue
				}
				var req btcjson.Request
				err = json.Unmarshal(msg, &req)
				if err != nil {
					return
				}
				reply, err := btcjson.MarshalResponse(
					btcjson.RpcVersion1, req.ID,
					int64(42), nil,
				)
				if err != nil {
					return
				}
				if err := conn.WriteMessage(
					websocket.TextMessage, reply,
				); err != nil {
					return
				}
			}
		},
	))
	t.Cleanup(func() {
		connsMu.Lock()
		for _, conn := range serverConns {
			_ = conn.Close()
		}
		connsMu.Unlock()
		srv.Close()
	})

	var eventsMu sync.Mutex
	var events []string
	recordEvent := func(ev string) {
		eventsMu.Lock()
		events = append(events, ev)
		eventsMu.Unlock()
	}

	inBlock := make(chan struct{})
	releaseBlock := make(chan struct{})
	var releaseBlockOnce sync.Once
	unblockBlock := func() {
		releaseBlockOnce.Do(func() {
			close(releaseBlock)
		})
	}

	inDisconnect := make(chan struct{})
	releaseDisconnect := make(chan struct{})
	var releaseDisconnectOnce sync.Once
	unblockDisconnect := func() {
		releaseDisconnectOnce.Do(func() {
			close(releaseDisconnect)
		})
	}

	var blockOnce sync.Once
	var disconnectOnce sync.Once
	var connectCount atomic.Int32
	conn2Connected := make(chan struct{})

	handlers := &NotificationHandlers{
		OnClientConnected: func() {
			idx := connectCount.Add(1)
			if idx == 2 {
				recordEvent("connected-2")
				close(conn2Connected)
			}
		},
		OnBlockConnected: func(*chainhash.Hash, int32, time.Time) {
			blockOnce.Do(func() {
				close(inBlock)
				<-releaseBlock
				recordEvent("block-1-done")
			})
		},
		OnClientDisconnected: func() {
			disconnectOnce.Do(func() {
				recordEvent("disconnected-1-start")
				close(inDisconnect)
				<-releaseDisconnect
				recordEvent("disconnected-1-done")
			})
		},
	}

	host := strings.TrimPrefix(srv.URL, "http://")
	client, err := New(&ConnConfig{
		Host:         host,
		Endpoint:     "ws",
		User:         "user",
		Pass:         "pass",
		DisableTLS:   true,
		HTTPPostMode: false,
	}, handlers)
	require.NoError(t, err)
	t.Cleanup(func() {
		unblockBlock()
		unblockDisconnect()
		client.Shutdown()
		client.WaitForShutdown()
	})

	// Act: pause socket 1 inside OnBlockConnected, trigger Disconnect,
	// verify OnClientDisconnected waits for OnBlockConnected, then verify
	// socket 2 waits for OnClientDisconnected before connecting.
	select {
	case <-inBlock:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "timed out waiting for block callback")
	}

	client.Disconnect()

	select {
	case <-inDisconnect:
		require.FailNow(
			t, "OnClientDisconnected fired before "+
				"OnBlockConnected returned",
		)
	case <-time.After(100 * time.Millisecond):
	}

	unblockBlock()

	select {
	case <-inDisconnect:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "timed out waiting for OnClientDisconnected")
	}

	select {
	case <-conn2Accepted:
		require.FailNow(
			t, "socket 2 connected before OnClientDisconnected "+
				"returned",
		)
	case <-time.After(100 * time.Millisecond):
	}

	unblockDisconnect()

	select {
	case <-conn2Connected:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "timed out waiting for socket 2 connect")
	}

	// Assert: callbacks executed in strict happens-before order and
	// socket 2 serves RPC requests cleanly.
	eventsMu.Lock()
	got := append([]string(nil), events...)
	eventsMu.Unlock()
	require.Equal(t, []string{
		"block-1-done",
		"disconnected-1-start",
		"disconnected-1-done",
		"connected-2",
	}, got)

	count, err := client.GetBlockCount()
	require.NoError(t, err)
	require.Equal(t, int64(42), count)
}

// TestWSOnClientDisconnectedDisableAutoReconnect verifies that
// OnClientDisconnected fires once when a connection drops with
// DisableAutoReconnect enabled.
func TestWSOnClientDisconnectedDisableAutoReconnect(t *testing.T) {
	t.Parallel()

	// Arrange a server that closes socket 1 on signal.
	upgrader := websocket.Upgrader{}
	closeConn := make(chan struct{})
	var closeOnce sync.Once
	triggerClose := func() {
		closeOnce.Do(func() {
			close(closeConn)
		})
	}

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			<-closeConn
			_ = conn.Close()
		},
	))
	t.Cleanup(func() {
		triggerClose()
		srv.Close()
	})

	var disconnectCount atomic.Int32
	disconnected := make(chan struct{})
	handlers := &NotificationHandlers{
		OnClientDisconnected: func() {
			if disconnectCount.Add(1) == 1 {
				close(disconnected)
			}
		},
	}

	host := strings.TrimPrefix(srv.URL, "http://")
	client, err := New(&ConnConfig{
		Host:                 host,
		Endpoint:             "ws",
		User:                 "user",
		Pass:                 "pass",
		DisableTLS:           true,
		DisableAutoReconnect: true,
		HTTPPostMode:         false,
	}, handlers)
	require.NoError(t, err)
	t.Cleanup(func() {
		client.Shutdown()
		client.WaitForShutdown()
	})

	// Act: close the server side of the websocket and wait for shutdown.
	triggerClose()

	select {
	case <-disconnected:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "timed out waiting for OnClientDisconnected")
	}

	client.WaitForShutdown()

	// Assert: OnClientDisconnected fired exactly once.
	require.Equal(t, int32(1), disconnectCount.Load())
}

// TestWSOnClientDisconnectedOnShutdown verifies that OnClientDisconnected fires
// once before WaitForShutdown returns on explicit client Shutdown.
func TestWSOnClientDisconnectedOnShutdown(t *testing.T) {
	t.Parallel()

	// Arrange a loopback websocket server.
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		},
	))
	t.Cleanup(srv.Close)

	var disconnectCount atomic.Int32
	handlers := &NotificationHandlers{
		OnClientDisconnected: func() {
			disconnectCount.Add(1)
		},
	}

	host := strings.TrimPrefix(srv.URL, "http://")
	client, err := New(&ConnConfig{
		Host:         host,
		Endpoint:     "ws",
		User:         "user",
		Pass:         "pass",
		DisableTLS:   true,
		HTTPPostMode: false,
	}, handlers)
	require.NoError(t, err)

	// Act: shut down the client and wait for all handlers to finish.
	client.Shutdown()
	client.WaitForShutdown()

	// Assert: OnClientDisconnected ran exactly once prior to shutdown
	// completion.
	require.Equal(t, int32(1), disconnectCount.Load())
}

// TestWSReconnectReplaysLoadTxFilterBeforeNotifyBlocks verifies that automatic
// reconnect replays accumulated LoadTxFilter watches (with reload=false)
// before NotifyBlocks, and invokes OnClientConnected only after reregistration
// finishes.
func TestWSReconnectReplaysLoadTxFilterBeforeNotifyBlocks(t *testing.T) {
	t.Parallel()

	// Arrange a loopback server that records the exact RPC sequence on
	// socket 2 and answers loadtxfilter and notifyblocks requests.
	addr1, err := address.NewAddressWitnessPubKeyHash(
		make([]byte, 20), &chaincfg.RegressionNetParams,
	)
	require.NoError(t, err)
	hash2 := make([]byte, 20)
	hash2[0] = 1
	addr2, err := address.NewAddressWitnessPubKeyHash(
		hash2, &chaincfg.RegressionNetParams,
	)
	require.NoError(t, err)
	op1 := wire.OutPoint{Hash: chainhash.Hash{1}, Index: 0}
	op2 := wire.OutPoint{Hash: chainhash.Hash{2}, Index: 1}

	upgrader := websocket.Upgrader{}
	var connCount atomic.Int32
	var eventsMu sync.Mutex
	var conn2Methods []string
	var replayedReload bool
	var replayedAddrs []string
	var replayedOutPoints []btcjson.OutPoint

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()

			idx := connCount.Add(1)
			for {
				_, msg, err := conn.ReadMessage()
				if err != nil {
					return
				}
				var req btcjson.Request
				err = json.Unmarshal(msg, &req)
				if err != nil {
					return
				}
				if idx == 2 {
					eventsMu.Lock()
					conn2Methods = append(conn2Methods, req.Method)
					if req.Method == "loadtxfilter" {
						cmd, err := btcjson.UnmarshalCmd(&req)
						if err == nil {
							ltf := cmd.(*btcjson.LoadTxFilterCmd)
							replayedReload = ltf.Reload
							replayedAddrs = append(
								[]string(nil), ltf.Addresses...,
							)
							replayedOutPoints = append(
								[]btcjson.OutPoint(nil),
								ltf.OutPoints...,
							)
						}
					}
					eventsMu.Unlock()
				}
				raw, err := btcjson.MarshalResponse(
					btcjson.RpcVersion1, req.ID, nil, nil,
				)
				if err != nil {
					return
				}
				if err := conn.WriteMessage(
					websocket.TextMessage, raw,
				); err != nil {
					return
				}
			}
		},
	))
	t.Cleanup(srv.Close)

	var connectCount atomic.Int32
	conn2Connected := make(chan struct{})
	var methodsAtConnect []string
	handlers := &NotificationHandlers{
		OnClientConnected: func() {
			if connectCount.Add(1) == 2 {
				eventsMu.Lock()
				methodsAtConnect = append(
					[]string(nil), conn2Methods...,
				)
				eventsMu.Unlock()
				close(conn2Connected)
			}
		},
	}

	host := strings.TrimPrefix(srv.URL, "http://")
	client, err := New(&ConnConfig{
		Host:         host,
		Endpoint:     "ws",
		User:         "user",
		Pass:         "pass",
		DisableTLS:   true,
		HTTPPostMode: false,
	}, handlers)
	require.NoError(t, err)
	t.Cleanup(func() {
		client.Shutdown()
		client.WaitForShutdown()
	})

	// Act: register LoadTxFilter (reload then additive) and NotifyBlocks,
	// disconnect socket 1, and wait for socket 2 OnClientConnected.
	require.NoError(t, client.LoadTxFilter(
		true, []address.Address{addr1}, []wire.OutPoint{op1},
	))
	require.NoError(t, client.LoadTxFilter(
		false, []address.Address{addr2}, []wire.OutPoint{op2},
	))
	require.NoError(t, client.NotifyBlocks())

	client.Disconnect()

	select {
	case <-conn2Connected:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "timed out waiting for socket 2 connect")
	}

	// Assert: loadtxfilter ran before notifyblocks and both completed
	// before OnClientConnected, carrying all accumulated watches with
	// reload=false.
	require.Equal(t, []string{"loadtxfilter", "notifyblocks"}, methodsAtConnect)
	eventsMu.Lock()
	defer eventsMu.Unlock()
	require.False(t, replayedReload)
	require.ElementsMatch(t, []string{
		addr1.EncodeAddress(),
		addr2.EncodeAddress(),
	}, replayedAddrs)
	require.ElementsMatch(t, []btcjson.OutPoint{
		newOutPointFromWire(&op1),
		newOutPointFromWire(&op2),
	}, replayedOutPoints)
}

// TestWSReconnectLoadTxFilterReloadClearsPriorState verifies that a subsequent
// LoadTxFilter(reload=true, ...) replaces tracked filter state so reconnect
// replays only the reloaded watches.
func TestWSReconnectLoadTxFilterReloadClearsPriorState(t *testing.T) {
	t.Parallel()

	// Arrange two distinct addresses and a loopback server capturing the
	// replayed loadtxfilter command on socket 2.
	addr1, err := address.NewAddressWitnessPubKeyHash(
		make([]byte, 20), &chaincfg.RegressionNetParams,
	)
	require.NoError(t, err)
	hash2 := make([]byte, 20)
	hash2[0] = 2
	addr2, err := address.NewAddressWitnessPubKeyHash(
		hash2, &chaincfg.RegressionNetParams,
	)
	require.NoError(t, err)
	op1 := wire.OutPoint{Hash: chainhash.Hash{9}, Index: 3}

	upgrader := websocket.Upgrader{}
	var connCount atomic.Int32
	var mu sync.Mutex
	var replayedAddrs []string
	var replayedOutPoints []btcjson.OutPoint

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()

			idx := connCount.Add(1)
			for {
				_, msg, err := conn.ReadMessage()
				if err != nil {
					return
				}
				var req btcjson.Request
				err = json.Unmarshal(msg, &req)
				if err != nil {
					return
				}
				if idx == 2 && req.Method == "loadtxfilter" {
					cmd, err := btcjson.UnmarshalCmd(&req)
					if err == nil {
						ltf := cmd.(*btcjson.LoadTxFilterCmd)
						mu.Lock()
						replayedAddrs = append(
							[]string(nil), ltf.Addresses...,
						)
						replayedOutPoints = append(
							[]btcjson.OutPoint(nil),
							ltf.OutPoints...,
						)
						mu.Unlock()
					}
				}
				raw, err := btcjson.MarshalResponse(
					btcjson.RpcVersion1, req.ID, nil, nil,
				)
				if err != nil {
					return
				}
				if err := conn.WriteMessage(
					websocket.TextMessage, raw,
				); err != nil {
					return
				}
			}
		},
	))
	t.Cleanup(srv.Close)

	var connectCount atomic.Int32
	conn2Connected := make(chan struct{})
	handlers := &NotificationHandlers{
		OnClientConnected: func() {
			if connectCount.Add(1) == 2 {
				close(conn2Connected)
			}
		},
	}

	host := strings.TrimPrefix(srv.URL, "http://")
	client, err := New(&ConnConfig{
		Host:         host,
		Endpoint:     "ws",
		User:         "user",
		Pass:         "pass",
		DisableTLS:   true,
		HTTPPostMode: false,
	}, handlers)
	require.NoError(t, err)
	t.Cleanup(func() {
		client.Shutdown()
		client.WaitForShutdown()
	})

	// Act: load addr1+op1, reload with only addr2, then reconnect.
	require.NoError(t, client.LoadTxFilter(
		true, []address.Address{addr1}, []wire.OutPoint{op1},
	))
	require.NoError(t, client.LoadTxFilter(
		true, []address.Address{addr2}, nil,
	))

	client.Disconnect()

	select {
	case <-conn2Connected:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "timed out waiting for socket 2 connect")
	}

	// Assert: only addr2 and no outpoints were replayed on reconnect.
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{addr2.EncodeAddress()}, replayedAddrs)
	require.Empty(t, replayedOutPoints)
}

// TestWSReconnectSetReconnectTxFilterInOnClientDisconnected verifies that
// calling SetReconnectTxFilter from OnClientDisconnected seeds transient
// watches ahead of notifyblocks on reconnect, and that replacing it with an
// empty snapshot on a subsequent disconnect drops the retired watches.
func TestWSReconnectSetReconnectTxFilterInOnClientDisconnected(t *testing.T) {
	t.Parallel()

	// Arrange an explicit watched address, an auto-indexed outpoint to
	// seed on disconnect 1 and clear on disconnect 2, and a loopback
	// server capturing socket 2 and socket 3 RPCs.
	addr1, err := address.NewAddressWitnessPubKeyHash(
		make([]byte, 20), &chaincfg.RegressionNetParams,
	)
	require.NoError(t, err)
	opAuto := wire.OutPoint{Hash: chainhash.Hash{7}, Index: 2}

	upgrader := websocket.Upgrader{}
	var connCount atomic.Int32
	var eventsMu sync.Mutex
	connMethods := make(map[int32][]string)
	replayedAddrs := make(map[int32][]string)
	replayedOutPoints := make(map[int32][]btcjson.OutPoint)

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()

			idx := connCount.Add(1)
			for {
				_, msg, err := conn.ReadMessage()
				if err != nil {
					return
				}
				var req btcjson.Request
				err = json.Unmarshal(msg, &req)
				if err != nil {
					return
				}
				if idx >= 2 {
					eventsMu.Lock()
					connMethods[idx] = append(connMethods[idx], req.Method)
					if req.Method == "loadtxfilter" {
						cmd, err := btcjson.UnmarshalCmd(&req)
						if err == nil {
							ltf := cmd.(*btcjson.LoadTxFilterCmd)
							replayedAddrs[idx] = append(
								[]string(nil), ltf.Addresses...,
							)
							replayedOutPoints[idx] = append(
								[]btcjson.OutPoint(nil),
								ltf.OutPoints...,
							)
						}
					}
					eventsMu.Unlock()
				}
				raw, err := btcjson.MarshalResponse(
					btcjson.RpcVersion1, req.ID, nil, nil,
				)
				if err != nil {
					return
				}
				if err := conn.WriteMessage(
					websocket.TextMessage, raw,
				); err != nil {
					return
				}
			}
		},
	))
	t.Cleanup(srv.Close)

	var client *Client
	var disconnectCount atomic.Int32
	var connectCount atomic.Int32
	conn2Connected := make(chan struct{})
	conn3Connected := make(chan struct{})
	var conn2MethodsAtConnect []string
	handlers := &NotificationHandlers{
		OnClientDisconnected: func() {
			if disconnectCount.Add(1) == 1 {
				client.SetReconnectTxFilter(nil, []wire.OutPoint{opAuto})
			} else {
				client.SetReconnectTxFilter(nil, nil)
			}
		},
		OnClientConnected: func() {
			switch connectCount.Add(1) {
			case 2:
				eventsMu.Lock()
				conn2MethodsAtConnect = append(
					[]string(nil), connMethods[2]...,
				)
				eventsMu.Unlock()
				close(conn2Connected)
			case 3:
				close(conn3Connected)
			}
		},
	}

	host := strings.TrimPrefix(srv.URL, "http://")
	client, err = New(&ConnConfig{
		Host:         host,
		Endpoint:     "ws",
		User:         "user",
		Pass:         "pass",
		DisableTLS:   true,
		HTTPPostMode: false,
	}, handlers)
	require.NoError(t, err)
	t.Cleanup(func() {
		client.Shutdown()
		client.WaitForShutdown()
	})

	// Act: load addr1, enable NotifyBlocks, disconnect once with opAuto
	// seeded, then disconnect again with an empty snapshot.
	require.NoError(t, client.LoadTxFilter(
		false, []address.Address{addr1}, nil,
	))
	require.NoError(t, client.NotifyBlocks())

	client.Disconnect()
	select {
	case <-conn2Connected:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "timed out waiting for socket 2 connect")
	}

	client.Disconnect()
	select {
	case <-conn3Connected:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "timed out waiting for socket 3 connect")
	}

	// Assert: socket 2 replayed addr1 and opAuto ahead of notifyblocks,
	// while socket 3 dropped the retired opAuto while retaining addr1.
	require.Equal(
		t, []string{"loadtxfilter", "notifyblocks"},
		conn2MethodsAtConnect,
	)
	eventsMu.Lock()
	defer eventsMu.Unlock()
	require.Equal(t, []string{addr1.EncodeAddress()}, replayedAddrs[2])
	require.Equal(t, []btcjson.OutPoint{
		newOutPointFromWire(&opAuto),
	}, replayedOutPoints[2])
	require.Equal(t, []string{addr1.EncodeAddress()}, replayedAddrs[3])
	require.Empty(t, replayedOutPoints[3])
}

// TestWSReconnectRejectedLoadTxFilterNotReplayed verifies that a server-
// rejected LoadTxFilter RPC is not recorded in notificationState, so a
// subsequent reconnect does not replay the rejected command into a disconnect
// churn loop.
func TestWSReconnectRejectedLoadTxFilterNotReplayed(t *testing.T) {
	t.Parallel()

	// Arrange a loopback server that rejects loadtxfilter with a JSON-RPC
	// error and records all methods received on socket 2.
	addr1, err := address.NewAddressWitnessPubKeyHash(
		make([]byte, 20), &chaincfg.RegressionNetParams,
	)
	require.NoError(t, err)

	upgrader := websocket.Upgrader{}
	var connCount atomic.Int32
	var eventsMu sync.Mutex
	var conn2Methods []string

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()

			idx := connCount.Add(1)
			for {
				_, msg, err := conn.ReadMessage()
				if err != nil {
					return
				}
				var req btcjson.Request
				err = json.Unmarshal(msg, &req)
				if err != nil {
					return
				}
				if idx >= 2 {
					eventsMu.Lock()
					conn2Methods = append(
						conn2Methods, req.Method,
					)
					eventsMu.Unlock()
				}

				var result any
				var rpcErr *btcjson.RPCError
				switch req.Method {
				case "loadtxfilter":
					rpcErr = &btcjson.RPCError{
						Code:    -32601,
						Message: "Method not found",
					}
				case "getblockcount":
					result = int64(77)
				}

				raw, err := btcjson.MarshalResponse(
					btcjson.RpcVersion1, req.ID,
					result, rpcErr,
				)
				if err != nil {
					return
				}
				if err := conn.WriteMessage(
					websocket.TextMessage, raw,
				); err != nil {
					return
				}
			}
		},
	))
	t.Cleanup(srv.Close)

	var connectCount atomic.Int32
	conn2Connected := make(chan struct{})
	handlers := &NotificationHandlers{
		OnClientConnected: func() {
			if connectCount.Add(1) == 2 {
				close(conn2Connected)
			}
		},
	}

	host := strings.TrimPrefix(srv.URL, "http://")
	client, err := New(&ConnConfig{
		Host:         host,
		Endpoint:     "ws",
		User:         "user",
		Pass:         "pass",
		DisableTLS:   true,
		HTTPPostMode: false,
	}, handlers)
	require.NoError(t, err)
	t.Cleanup(func() {
		client.Shutdown()
		client.WaitForShutdown()
	})

	// Act: issue a LoadTxFilter that the server rejects, then reconnect
	// and issue a regular RPC on socket 2.
	err = client.LoadTxFilter(false, []address.Address{addr1}, nil)
	require.Error(t, err)

	client.Disconnect()

	select {
	case <-conn2Connected:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "timed out waiting for socket 2 connect")
	}

	count, err := client.GetBlockCount()
	require.NoError(t, err)
	require.Equal(t, int64(77), count)

	// Assert: loadtxfilter was not replayed on socket 2 and the client
	// stayed connected on socket 2 without churning.
	eventsMu.Lock()
	defer eventsMu.Unlock()
	require.NotContains(t, conn2Methods, "loadtxfilter")
	require.Equal(t, int32(2), connCount.Load())
}

// TestWSReconnectInterruptedLoadTxFilterNotResent verifies that when a
// replacement socket drops mid-loadtxfilter during reregisterNtfns and the
// caller clears SetReconnectTxFilter before the next reconnect, the abandoned
// loadtxfilter request is neither resent after notifyblocks nor allowed to
// disconnect the newer socket.
func TestWSReconnectInterruptedLoadTxFilterNotResent(t *testing.T) {
	t.Parallel()

	// Arrange a loopback server where socket 2 drops immediately after
	// reading the replayed loadtxfilter without replying, and socket 3
	// records every method and answers normally.
	addr1, err := address.NewAddressWitnessPubKeyHash(
		make([]byte, 20), &chaincfg.RegressionNetParams,
	)
	require.NoError(t, err)
	opAuto := wire.OutPoint{Hash: chainhash.Hash{8}, Index: 1}

	upgrader := websocket.Upgrader{}
	var connCount atomic.Int32
	var eventsMu sync.Mutex
	var conn3Methods []string
	var conn3Addrs []string
	var conn3OutPoints []btcjson.OutPoint

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()

			idx := connCount.Add(1)
			for {
				_, msg, err := conn.ReadMessage()
				if err != nil {
					return
				}
				var req btcjson.Request
				err = json.Unmarshal(msg, &req)
				if err != nil {
					return
				}
				if idx == 2 && req.Method == "loadtxfilter" {
					// Drop socket 2 before replying.
					return
				}
				if idx >= 3 {
					eventsMu.Lock()
					conn3Methods = append(
						conn3Methods, req.Method,
					)
					if req.Method == "loadtxfilter" {
						cmd, err := btcjson.UnmarshalCmd(
							&req,
						)
						if err == nil {
							ltf, ok := cmd.(*btcjson.LoadTxFilterCmd)
							if ok {
								conn3Addrs = append(
									conn3Addrs,
									ltf.Addresses...,
								)
								conn3OutPoints = append(
									conn3OutPoints,
									ltf.OutPoints...,
								)
							}
						}
					}
					eventsMu.Unlock()
				}

				var result any
				if req.Method == "getblockcount" {
					result = int64(99)
				}
				raw, err := btcjson.MarshalResponse(
					btcjson.RpcVersion1, req.ID,
					result, nil,
				)
				if err != nil {
					return
				}
				if err := conn.WriteMessage(
					websocket.TextMessage, raw,
				); err != nil {
					return
				}
			}
		},
	))
	t.Cleanup(srv.Close)

	var client *Client
	var disconnectCount atomic.Int32
	var connectCount atomic.Int32
	conn3Connected := make(chan struct{})
	var methodsAtConnect []string
	handlers := &NotificationHandlers{
		OnClientDisconnected: func() {
			if disconnectCount.Add(1) == 1 {
				client.SetReconnectTxFilter(
					nil, []wire.OutPoint{opAuto},
				)
			} else {
				client.SetReconnectTxFilter(nil, nil)
			}
		},
		OnClientConnected: func() {
			if connectCount.Add(1) == 2 {
				eventsMu.Lock()
				methodsAtConnect = append(
					[]string(nil), conn3Methods...,
				)
				eventsMu.Unlock()
				close(conn3Connected)
			}
		},
	}

	host := strings.TrimPrefix(srv.URL, "http://")
	client, err = New(&ConnConfig{
		Host:         host,
		Endpoint:     "ws",
		User:         "user",
		Pass:         "pass",
		DisableTLS:   true,
		HTTPPostMode: false,
	}, handlers)
	require.NoError(t, err)
	t.Cleanup(func() {
		client.Shutdown()
		client.WaitForShutdown()
	})

	// Act: load addr1 and NotifyBlocks on socket 1, then disconnect so
	// socket 2 drops mid-loadtxfilter and socket 3 connects after
	// SetReconnectTxFilter(nil, nil) clears opAuto.
	require.NoError(t, client.LoadTxFilter(
		false, []address.Address{addr1}, nil,
	))
	require.NoError(t, client.NotifyBlocks())

	client.Disconnect()

	select {
	case <-conn3Connected:
	case <-time.After(3 * time.Second):
		require.FailNow(t, "timed out waiting for socket 3 connect")
	}

	count, err := client.GetBlockCount()
	require.NoError(t, err)
	require.Equal(t, int64(99), count)

	// Assert: socket 3 replayed only loadtxfilter then notifyblocks with
	// no stale resend of socket 2's loadtxfilter, opAuto stayed cleared,
	// and socket 3 was not disconnected by socket 2's abandoned goroutine.
	require.Equal(
		t, []string{"loadtxfilter", "notifyblocks"}, methodsAtConnect,
	)
	eventsMu.Lock()
	defer eventsMu.Unlock()
	require.Equal(t, []string{addr1.EncodeAddress()}, conn3Addrs)
	require.Empty(t, conn3OutPoints)
	require.Equal(t, int32(3), connCount.Load())
}

// TestWSReconnectQueuedRequestWhileDisconnectedNotDuplicatedOrReordered
// verifies that requests admitted while disconnected (whether sent immediately
// or paused between admission and sendMessage across socket 2 activation)
// arrive on socket 2 only after loadtxfilter and notifyblocks with no
// duplicate request IDs, and that a fresh post-reconnect request admitted
// during reregisterNtfns sends immediately without being resent a second time.
func TestWSReconnectQueuedRequestWhileDisconnectedNotDuplicatedOrReordered(
	t *testing.T) {

	t.Parallel()

	// Arrange: start a loopback server that gates socket 2's upgrade until
	// offline requests are queued, holds socket 2's loadtxfilter reply so
	// reregisterNtfns stays in flight while a paused offline send and a
	// fresh post-reconnect RPC run, and holds the fresh RPC's reply past
	// OnClientConnected so it remains in requestList during resendRequests.
	upgrader := websocket.Upgrader{}
	var connCount atomic.Int32
	allowUpgrade2 := make(chan struct{})
	releaseLoadTxFilter := make(chan struct{})
	releaseFreshReply := make(chan struct{})
	isClosed := func(ch <-chan struct{}) bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}
	closeIfOpen := func(ch chan struct{}) {
		if !isClosed(ch) {
			close(ch)
		}
	}

	conn2ReqCh := make(chan btcjson.Request, 64)
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			idx := connCount.Add(1)
			if idx == 2 {
				<-allowUpgrade2
			}
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()

			// Serialize websocket writes because held replies send
			// from helper goroutines on socket 2.
			var writeMu sync.Mutex
			reply := func(id any, result any) error {
				raw, err := btcjson.MarshalResponse(
					btcjson.RpcVersion1, id, result, nil,
				)
				if err != nil {
					return err
				}
				writeMu.Lock()
				defer writeMu.Unlock()
				return conn.WriteMessage(
					websocket.TextMessage, raw,
				)
			}

			// replyAfter waits for gate to close before writing
			// result so held replies are committed before
			// publishing the request to the test goroutine.
			replyAfter := func(gate <-chan struct{}, id any,
				result any) {

				go func() {
					<-gate
					_ = reply(id, result)
				}()
			}

			for {
				var req btcjson.Request
				if err := conn.ReadJSON(&req); err != nil {
					return
				}

				var result any
				if req.Method == "getblockcount" {
					result = int64(77)
				}

				if idx == 2 {
					if req.Method == "loadtxfilter" {
						replyAfter(
							releaseLoadTxFilter,
							req.ID, nil,
						)
						conn2ReqCh <- req
						continue
					}

					// Commit to holding fresh socket 2
					// requests before publishing on
					// conn2ReqCh so the test cannot
					// release loadtxfilter before the
					// server decides to hold them.
					isFresh := req.Method ==
						"getblockcount" ||
						req.Method == "rescan"
					if isFresh && !isClosed(
						releaseLoadTxFilter,
					) {
						replyAfter(
							releaseFreshReply,
							req.ID, result,
						)
						conn2ReqCh <- req
						continue
					}
					conn2ReqCh <- req
				}

				if err := reply(req.ID, result); err != nil {
					return
				}
			}
		},
	))
	t.Cleanup(func() {
		closeIfOpen(allowUpgrade2)
		closeIfOpen(releaseLoadTxFilter)
		closeIfOpen(releaseFreshReply)
		srv.Close()
	})

	conn1Connected := make(chan struct{})
	disconnected1 := make(chan struct{})
	conn2Connected := make(chan struct{})
	var disconnectCount, connectCount atomic.Int32
	client, err := New(&ConnConfig{
		Host:       strings.TrimPrefix(srv.URL, "http://"),
		Endpoint:   "ws",
		User:       "user",
		Pass:       "pass",
		DisableTLS: true,
	}, &NotificationHandlers{
		OnClientDisconnected: func() {
			if disconnectCount.Add(1) == 1 {
				close(disconnected1)
			}
		},
		OnClientConnected: func() {
			switch connectCount.Add(1) {
			case 1:
				close(conn1Connected)
			case 2:
				close(conn2Connected)
			}
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		closeIfOpen(allowUpgrade2)
		closeIfOpen(releaseLoadTxFilter)
		closeIfOpen(releaseFreshReply)
		client.Shutdown()
		client.WaitForShutdown()
	})

	select {
	case <-conn1Connected:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "timed out waiting for socket 1 connect")
	}
	require.NoError(t, client.LoadTxFilter(true, nil, nil))
	require.NoError(t, client.NotifyBlocks())

	// Act: disconnect socket 1, wait for its handlers to drain while
	// socket 2's upgrade is held, queue 10 offline GetBlockCountAsync
	// calls, and admit 1 additional offline request paused before
	// sendMessage.
	client.Disconnect()
	select {
	case <-disconnected1:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "timed out waiting for socket 1 disconnect")
	}

	const numOffline = 10
	offlineFutures := make([]FutureGetBlockCountResult, numOffline)
	for i := range offlineFutures {
		offlineFutures[i] = client.GetBlockCountAsync()
	}

	pausedID := client.NextID()
	pausedJSON, err := btcjson.MarshalCmd(
		btcjson.RpcVersion1, pausedID, btcjson.NewGetBlockCountCmd(),
	)
	require.NoError(t, err)
	pausedReq := &jsonRequest{
		id:             pausedID,
		method:         "getblockcount",
		cmd:            btcjson.NewGetBlockCountCmd(),
		marshalledJSON: pausedJSON,
		responseChan:   make(chan *Response, 1),
	}
	pausedSendChan, pausedDisconnect, err := client.addRequest(pausedReq)
	require.NoError(t, err)

	// Allow socket 2 to connect, wait for loadtxfilter, resume the paused
	// offline send, and submit fresh post-reconnect GetBlockCountAsync and
	// RescanAsync calls while loadtxfilter is still awaiting its reply.
	closeIfOpen(allowUpgrade2)
	var got []btcjson.Request
	readReq := func(label string) btcjson.Request {
		t.Helper()
		select {
		case req := <-conn2ReqCh:
			got = append(got, req)
			return req
		case <-time.After(2 * time.Second):
			require.FailNowf(t, "timed out waiting for %s", label)
			return btcjson.Request{}
		}
	}

	require.Equal(t, "loadtxfilter", readReq("loadtxfilter").Method)
	client.sendMessage(pausedSendChan, pausedDisconnect, pausedJSON)
	freshFuture := client.GetBlockCountAsync()
	freshReq := readReq("fresh getblockcount")
	require.Equal(t, "getblockcount", freshReq.Method)
	require.NotEqual(t, float64(pausedID), freshReq.ID)

	freshRescan := client.RescanAsync(
		chaincfg.RegressionNetParams.GenesisHash, nil, nil,
	)
	freshRescanReq := readReq("fresh rescan")
	require.Equal(t, "rescan", freshRescanReq.Method)

	// Release loadtxfilter so notifyblocks, pending resends, and
	// OnClientConnected finish while both fresh RPCs stay pending on the
	// server; confirm neither was resolved early, then release them and
	// send a final barrier RPC.
	closeIfOpen(releaseLoadTxFilter)
	select {
	case <-conn2Connected:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "timed out waiting for socket 2 connect")
	}

	select {
	case <-freshFuture:
		require.FailNow(t, "fresh RPC answered before resend scan end")
	default:
	}
	select {
	case <-freshRescan:
		require.FailNow(t, "fresh rescan answered before scan end")
	default:
	}

	for _, fut := range offlineFutures {
		count, err := fut.Receive()
		require.NoError(t, err)
		require.Equal(t, int64(77), count)
	}
	pausedBytes, err := ReceiveFuture(pausedReq.responseChan)
	require.NoError(t, err)
	var pausedCount int64
	require.NoError(t, json.Unmarshal(pausedBytes, &pausedCount))
	require.Equal(t, int64(77), pausedCount)

	closeIfOpen(releaseFreshReply)
	freshCount, err := freshFuture.Receive()
	require.NoError(t, err)
	require.Equal(t, int64(77), freshCount)
	require.NoError(t, freshRescan.Receive())

	barrierCount, err := client.GetBlockCount()
	require.NoError(t, err)
	require.Equal(t, int64(77), barrierCount)

	// The server sends every observed request on conn2ReqCh before writing
	// its reply to the synchronous GetBlockCount barrier above, so once
	// barrierCount returns every prior socket 2 request is already buffered
	// and can be drained without blocking.
	for {
		select {
		case req := <-conn2ReqCh:
			got = append(got, req)
		default:
			goto drained
		}
	}
drained:

	// Assert: socket 2 observed loadtxfilter, the single fresh
	// getblockcount and rescan, notifyblocks, all 11 offline getblockcount
	// requests (including pausedID), and the barrier RPC with zero
	// duplicate IDs.
	require.Len(t, got, 1+1+1+1+numOffline+1+1)
	require.Equal(t, "loadtxfilter", got[0].Method)
	require.Equal(t, freshReq.ID, got[1].ID)
	require.Equal(t, freshRescanReq.ID, got[2].ID)
	require.Equal(t, "notifyblocks", got[3].Method)

	seenIDs := make(map[any]struct{}, len(got))
	seenPaused := false
	for i, req := range got {
		_, dup := seenIDs[req.ID]
		require.Falsef(
			t, dup, "duplicate request ID %v at index %d",
			req.ID, i,
		)
		seenIDs[req.ID] = struct{}{}
		if i >= 4 {
			require.Equal(t, "getblockcount", req.Method)
			if req.ID == float64(pausedID) {
				seenPaused = true
			}
		}
	}
	require.True(t, seenPaused)
}

// newTestWSClient constructs a loopback websocket Client against srvURL and
// registers Shutdown and WaitForShutdown cleanup.
func newTestWSClient(t *testing.T, srvURL string,
	handlers *NotificationHandlers) *Client {

	t.Helper()
	client, err := New(&ConnConfig{
		Host:       strings.TrimPrefix(srvURL, "http://"),
		Endpoint:   "ws",
		User:       "user",
		Pass:       "pass",
		DisableTLS: true,
	}, handlers)
	require.NoError(t, err)
	t.Cleanup(func() {
		client.Shutdown()
		client.WaitForShutdown()
	})
	return client
}

// waitWSChan waits up to 3s for ch to close and fails the test with msg on
// timeout.
func waitWSChan(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		require.FailNow(t, msg)
	}
}

// writeWSJSONResult marshals and writes a successful JSON-RPC v1 response to
// conn.
func writeWSJSONResult(conn *websocket.Conn, id any, result any) error {
	raw, err := btcjson.MarshalResponse(
		btcjson.RpcVersion1, id, result, nil,
	)
	if err != nil {
		return err
	}
	return conn.WriteMessage(websocket.TextMessage, raw)
}

// TestWSReconnectInterruptedNotifyBlocksDrainsBeforeReconnect verifies that
// dropping socket 2 mid-notifyblocks cancels and removes socket 2's
// reregistration inside connWG before socket 3 connects, so socket 3 replays
// loadtxfilter, notifyblocks, and notifynewtransactions cleanly with no
// abandoned notifyblocks resend or hang.
func TestWSReconnectInterruptedNotifyBlocksDrainsBeforeReconnect(t *testing.T) {
	t.Parallel()

	// Arrange: start a loopback server where socket 2 answers loadtxfilter
	// and drops immediately after reading notifyblocks without replying,
	// while socket 3 records every received method and answers normally.
	upgrader := websocket.Upgrader{}
	var connCount atomic.Int32
	var eventsMu sync.Mutex
	var conn3Methods []string

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()

			idx := connCount.Add(1)
			for {
				var req btcjson.Request
				if err := conn.ReadJSON(&req); err != nil {
					return
				}
				if idx == 2 && req.Method == "notifyblocks" {
					return
				}
				if idx >= 3 {
					eventsMu.Lock()
					conn3Methods = append(
						conn3Methods, req.Method,
					)
					eventsMu.Unlock()
				}

				var result any
				if req.Method == "getblockcount" {
					result = int64(88)
				}
				if err := writeWSJSONResult(
					conn, req.ID, result,
				); err != nil {
					return
				}
			}
		},
	))
	t.Cleanup(srv.Close)

	var disconnectCount, connectCount atomic.Int32
	conn1Connected := make(chan struct{})
	conn3Connected := make(chan struct{})
	var methodsAtConnect []string
	var disconnectsAtConnect int32
	client := newTestWSClient(t, srv.URL, &NotificationHandlers{
		OnClientDisconnected: func() {
			disconnectCount.Add(1)
		},
		OnClientConnected: func() {
			switch connectCount.Add(1) {
			case 1:
				close(conn1Connected)
			case 2:
				disconnectsAtConnect = disconnectCount.Load()
				eventsMu.Lock()
				methodsAtConnect = append(
					[]string(nil), conn3Methods...,
				)
				eventsMu.Unlock()
				close(conn3Connected)
			}
		},
	})

	// Act: wait for socket 1's initial OnClientConnected, register
	// LoadTxFilter, NotifyBlocks, and NotifyNewTransactions on socket 1,
	// disconnect so socket 2 drops mid-notifyblocks, wait for socket 3 to
	// connect, and issue a regular RPC on socket 3.
	waitWSChan(t, conn1Connected, "timeout waiting for socket 1 connect")
	require.NoError(t, client.LoadTxFilter(true, nil, nil))
	require.NoError(t, client.NotifyBlocks())
	require.NoError(t, client.NotifyNewTransactions(false))

	client.Disconnect()
	waitWSChan(t, conn3Connected, "timed out waiting for socket 3 connect")

	count, err := client.GetBlockCount()
	require.NoError(t, err)
	require.Equal(t, int64(88), count)

	// Assert: socket 2 drained through OnClientDisconnected before socket 3
	// connected, and socket 3 saw only one clean reregistration sequence
	// followed by getblockcount with no abandoned notifyblocks resend.
	require.Equal(t, int32(2), disconnectsAtConnect)
	require.Equal(t, []string{
		"loadtxfilter", "notifyblocks", "notifynewtransactions",
	}, methodsAtConnect)
	eventsMu.Lock()
	defer eventsMu.Unlock()
	require.Equal(t, []string{
		"loadtxfilter", "notifyblocks", "notifynewtransactions",
		"getblockcount",
	}, conn3Methods)
	require.Equal(t, int32(3), connCount.Load())
}

// TestWSReconnectWaitsForPendingResendBeforeNextDial verifies that
// disconnecting socket 2 while resendRequests is paused inside the post-replay
// pending-request scan delays both OnClientDisconnected and socket 3's dial
// until the resend worker exits, after which socket 3 completes the RPC.
func TestWSReconnectWaitsForPendingResendBeforeNextDial(t *testing.T) {
	t.Parallel()

	// Arrange: start a loopback server where socket 1 drops after reading
	// getblockcount without replying, socket 2's upgrade is gated until
	// requestLock is held, and socket 3 signals acceptance and answers.
	upgrader := websocket.Upgrader{}
	var connCount atomic.Int32
	allowUpgrade2 := make(chan struct{})
	conn2Upgraded := make(chan struct{})
	conn3Accepted := make(chan struct{})
	closeUpgrade2 := func() {
		select {
		case <-allowUpgrade2:
		default:
			close(allowUpgrade2)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			idx := connCount.Add(1)
			if idx == 2 {
				<-allowUpgrade2
			}
			if idx == 3 {
				close(conn3Accepted)
			}
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			if idx == 2 {
				close(conn2Upgraded)
			}

			for {
				var req btcjson.Request
				if err := conn.ReadJSON(&req); err != nil {
					return
				}
				if idx == 1 {
					return
				}
				if err := writeWSJSONResult(
					conn, req.ID, int64(55),
				); err != nil {
					return
				}
			}
		},
	))
	t.Cleanup(func() {
		closeUpgrade2()
		srv.Close()
	})

	disconnected1 := make(chan struct{})
	disconnected2 := make(chan struct{})
	var disconnectCount atomic.Int32
	client := newTestWSClient(t, srv.URL, &NotificationHandlers{
		OnClientDisconnected: func() {
			switch disconnectCount.Add(1) {
			case 1:
				close(disconnected1)
			case 2:
				close(disconnected2)
			}
		},
	})

	reqLocked := false
	unlockReq := func() {
		if reqLocked {
			reqLocked = false
			client.requestLock.Unlock()
		}
	}
	// Register after newTestWSClient so LIFO cleanup unlocks requestLock
	// and unblocks socket 2 before Shutdown acquires requestLock.
	t.Cleanup(func() {
		unlockReq()
		closeUpgrade2()
	})

	// Act: issue a pending RPC whose socket 1 drops before replying, lock
	// requestLock before allowing socket 2 so resendRequests blocks inside
	// its post-replay scan, then disconnect socket 2 via doDisconnect so
	// wsInHandler and wsOutHandler exit immediately without touching
	// requestLock.
	pendingFut := client.GetBlockCountAsync()
	waitWSChan(t, disconnected1, "timeout waiting for socket 1 disconnect")

	client.requestLock.Lock()
	reqLocked = true
	closeUpgrade2()

	waitWSChan(t, conn2Upgraded, "timeout waiting for socket 2 upgrade")
	require.Eventually(t, func() bool {
		return !client.Disconnected()
	}, 2*time.Second, 5*time.Millisecond)
	require.True(t, client.doDisconnect())

	// Assert: neither socket 2's OnClientDisconnected nor socket 3's dial
	// runs while resendRequests is still blocked in the pending-resend
	// scan; once released, both proceed and socket 3 completes the RPC.
	select {
	case <-disconnected2:
		require.FailNow(
			t, "OnClientDisconnected fired before resend exited",
		)
	case <-conn3Accepted:
		require.FailNow(t, "socket 3 dialed before resend exited")
	case <-time.After(150 * time.Millisecond):
	}

	unlockReq()
	waitWSChan(t, disconnected2, "timeout waiting for socket 2 disconnect")
	waitWSChan(t, conn3Accepted, "timeout waiting for socket 3 dial")

	count, err := pendingFut.Receive()
	require.NoError(t, err)
	require.Equal(t, int64(55), count)
}

// TestWSReconnectOnClientConnectedRPCNotDeadlockedByDisconnect verifies that a
// blocking RPC invoked inside reconnect OnClientConnected survives a
// subsequent disconnect and completes on socket 3 without deadlocking connWG.
func TestWSReconnectOnClientConnectedRPCNotDeadlockedByDisconnect(
	t *testing.T) {

	t.Parallel()

	// Arrange: start a loopback server where socket 2 drops immediately
	// after reading getblockcount from OnClientConnected without replying,
	// and socket 3 answers the resent getblockcount with 66.
	upgrader := websocket.Upgrader{}
	var connCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()

			idx := connCount.Add(1)
			for {
				var req btcjson.Request
				if err := conn.ReadJSON(&req); err != nil {
					return
				}
				if idx == 2 && req.Method == "getblockcount" {
					return
				}
				var result any
				if req.Method == "getblockcount" {
					result = int64(66)
				}
				if err := writeWSJSONResult(
					conn, req.ID, result,
				); err != nil {
					return
				}
			}
		},
	))
	t.Cleanup(srv.Close)

	type rpcResult struct {
		count int64
		err   error
	}

	var client *Client
	var connectCount atomic.Int32
	conn1Connected := make(chan struct{})
	callbackRes := make(chan rpcResult, 1)
	client = newTestWSClient(t, srv.URL, &NotificationHandlers{
		OnClientConnected: func() {
			switch connectCount.Add(1) {
			case 1:
				close(conn1Connected)
			case 2:
				count, err := client.GetBlockCount()
				callbackRes <- rpcResult{
					count: count,
					err:   err,
				}
			}
		},
	})

	// Act: wait for socket 1's initial OnClientConnected so ordinal 2
	// unambiguously identifies socket 2's reconnect callback, then
	// disconnect socket 1 so socket 2's OnClientConnected issues
	// GetBlockCount, drops mid-RPC, and completes on socket 3.
	waitWSChan(t, conn1Connected, "timeout waiting for socket 1 connect")
	client.Disconnect()

	// Assert: the blocking RPC inside OnClientConnected finishes on
	// socket 3 without deadlocking connWG.
	select {
	case res := <-callbackRes:
		require.NoError(t, res.err)
		require.Equal(t, int64(66), res.count)
	case <-time.After(3 * time.Second):
		require.FailNow(
			t, "timed out waiting for OnClientConnected RPC",
		)
	}
	require.Equal(t, int32(3), connCount.Load())
}

// TestWSShutdownInterruptsDialing verifies that shutting down a websocket
// client that can't reach its server returns right away instead of waiting for
// the connection attempt or for the backoff between attempts, both for the
// automatic reconnect and for Connect.
func TestWSShutdownInterruptsDialing(t *testing.T) {
	t.Parallel()

	dials := []struct {
		name string
		dial func(ctx context.Context) (net.Conn, error)
	}{
		{
			name: "backoff after failed attempt",
			dial: func(context.Context) (net.Conn, error) {
				return nil, errors.New("connection refused")
			},
		},
		{
			name: "opening the connection",
			dial: func(ctx context.Context) (net.Conn, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			},
		},
		{
			name: "stalled handshake",
			dial: func(context.Context) (net.Conn, error) {
				server, client := net.Pipe()
				go func() {
					_, _ = io.Copy(io.Discard, server)
				}()
				return client, nil
			},
		},
	}

	callers := []struct {
		name    string
		run     func(c *Client) error
		wantErr error
	}{
		{
			name: "reconnect",
			run: func(c *Client) error {
				c.wg.Add(1)
				c.doDisconnect()
				c.wsReconnectHandler()
				return nil
			},
		},
		{
			name: "connect",
			run: func(c *Client) error {
				return c.Connect(0)
			},
			wantErr: ErrClientShutdown,
		},
	}

	for _, caller := range callers {
		for _, d := range dials {
			t.Run(caller.name+"/"+d.name, func(t *testing.T) {
				t.Parallel()

				// Arrange a client that is trying to connect.
				dialing := make(chan struct{}, 1)
				netDial := func(ctx context.Context, _,
					_ string) (net.Conn, error) {

					select {
					case dialing <- struct{}{}:
					default:
					}
					return d.dial(ctx)
				}
				client, err := New(&ConnConfig{
					Host:                "127.0.0.1:8334",
					Endpoint:            "ws",
					User:                "user",
					Pass:                "pass",
					DisableTLS:          true,
					DisableConnectOnNew: true,
					netDialContext:      netDial,
				}, nil)
				require.NoError(t, err)

				runErr := make(chan error, 1)
				go func() {
					runErr <- caller.run(client)
				}()
				select {
				case <-dialing:
				case <-time.After(2 * time.Second):
					require.FailNow(t, "timed out waiting "+
						"for the dial")
				}

				// Act: shut the client down.
				done := make(chan struct{})
				go func() {
					client.Shutdown()
					client.WaitForShutdown()
					close(done)
				}()

				// Assert: neither the shutdown nor the caller
				// waits for the server.
				select {
				case <-done:
				case <-time.After(2 * time.Second):
					require.FailNow(t, "timed out waiting "+
						"for client shutdown")
				}
				select {
				case err := <-runErr:
					require.ErrorIs(t, err, caller.wantErr)
				case <-time.After(2 * time.Second):
					require.FailNow(t, "timed out waiting "+
						"for the caller to return")
				}
			})
		}
	}
}

// TestWSConnectAfterShutdown verifies that Connect doesn't dial once the client
// was shut down, since nothing would close the new connection anymore.
func TestWSConnectAfterShutdown(t *testing.T) {
	t.Parallel()

	client, err := New(&ConnConfig{
		Host:                "127.0.0.1:8334",
		Endpoint:            "ws",
		DisableTLS:          true,
		DisableConnectOnNew: true,
		netDialContext: func(context.Context, string, string) (net.Conn,
			error) {

			t.Error("unexpected dial after shutdown")
			return nil, errors.New("unexpected dial")
		},
	}, nil)
	require.NoError(t, err)

	client.Shutdown()
	require.ErrorIs(t, client.Connect(1), ErrClientShutdown)
}
