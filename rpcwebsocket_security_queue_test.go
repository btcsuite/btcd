package main

import (
	"net/http"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

// newQueueTestConnection returns the server end of an in-memory websocket.
func newQueueTestConnection(t *testing.T) *websocket.Conn {
	t.Helper()

	listener := newPipeListener()
	serverConn := make(chan *websocket.Conn, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter,
		r *http.Request) {

		conn, err := websocket.Upgrade(w, r, nil, 0, 0)
		if err == nil {
			serverConn <- conn
		}
	})}
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(func() { _ = srv.Close() })

	dialer := websocket.Dialer{NetDialContext: listener.dial}
	clientConn, _, err := dialer.Dial("ws://btcd/ws", nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = clientConn.Close() })

	return <-serverConn
}

// TestWebsocketFullReplyQueueDisconnectsNotificationClient checks that an
// unread client's full reply queue cannot hold the notification queue handler.
func TestWebsocketFullReplyQueueDisconnectsNotificationClient(t *testing.T) {
	c := &wsClient{
		conn:     newQueueTestConnection(t),
		ntfnChan: make(chan []byte, 1),
		sendChan: make(chan wsResponse, websocketSendBufferSize),
		quit:     make(chan struct{}),
	}
	for range cap(c.sendChan) {
		c.sendChan <- wsResponse{msg: []byte("unread reply")}
	}
	c.wg.Add(1)
	go c.notificationQueueHandler()
	t.Cleanup(func() {
		c.Disconnect()
		<-c.sendChan
		c.wg.Wait()
	})

	require.NoError(t, c.QueueNotification([]byte("block notification")))
	select {
	case <-c.quit:
	case <-time.After(time.Second):
		t.Fatal("full reply queue blocked notification handling")
	}
	require.ErrorIs(t, c.QueueNotification([]byte("next notification")),
		ErrClientQuit)
}
