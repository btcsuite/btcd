// Copyright (c) 2014-2017 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"bytes"
	"container/list"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/internal/socks"
	"github.com/gorilla/websocket"
)

var (
	// ErrInvalidAuth is an error to describe the condition where the client
	// is either unable to authenticate or the specified endpoint is
	// incorrect.
	ErrInvalidAuth = errors.New("authentication failure")

	// ErrInvalidEndpoint is an error to describe the condition where the
	// websocket handshake failed with the specified endpoint.
	ErrInvalidEndpoint = errors.New("the endpoint either does not support " +
		"websockets or does not exist")

	// ErrClientNotConnected is an error to describe the condition where a
	// websocket client has been created, but the connection was never
	// established.  This condition differs from ErrClientDisconnect, which
	// represents an established connection that was lost.
	ErrClientNotConnected = errors.New("the client was never connected")

	// ErrClientDisconnect is an error to describe the condition where the
	// client has been disconnected from the RPC server.  When the
	// DisableAutoReconnect option is not set, any outstanding futures
	// when a client disconnect occurs will return this error as will
	// any new requests.
	ErrClientDisconnect = errors.New("the client has been disconnected")

	// ErrClientShutdown is an error to describe the condition where the
	// client is either already shutdown, or in the process of shutting
	// down.  Any outstanding futures when a client shutdown occurs will
	// return this error as will any new requests.
	ErrClientShutdown = errors.New("the client has been shutdown")

	// ErrNotWebsocketClient is an error to describe the condition of
	// calling a Client method intended for a websocket client when the
	// client has been configured to run in HTTP POST mode instead.
	ErrNotWebsocketClient = errors.New("client is not configured for " +
		"websockets")

	// ErrClientAlreadyConnected is an error to describe the condition where
	// a new client connection cannot be established due to a websocket
	// client having already connected to the RPC server.
	ErrClientAlreadyConnected = errors.New("websocket client has already " +
		"connected")

	// ErrEmptyBatch is an error to describe that there is nothing to send.
	ErrEmptyBatch = errors.New("batch is empty")
)

const (
	// sendBufferSize is the number of elements the websocket send channel
	// can queue before blocking.
	sendBufferSize = 50

	// sendPostBufferSize is the number of elements the HTTP POST send
	// channel can queue before blocking.
	sendPostBufferSize = 100

	// connectionRetryInterval is the amount of time to wait in between
	// retries when automatically reconnecting to an RPC server.
	connectionRetryInterval = time.Second * 5

	// requestRetryInterval is the initial amount of time to wait in between
	// retries when sending HTTP POST requests.
	requestRetryInterval = time.Millisecond * 500

	// defaultHTTPTimeout is the default timeout for an http request, so the
	// request does not block indefinitely.
	defaultHTTPTimeout = time.Minute

	// sendPostRequestTries is the number of times to retry failed HTTP POST
	// requests before giving up.
	sendPostRequestTries = 10
)

// jsonRequest holds information about a json request that is used to properly
// detect, interpret, and deliver a reply to it.
type jsonRequest struct {
	id             uint64
	method         string
	cmd            interface{}
	marshalledJSON []byte
	responseChan   chan *Response

	// disconnect records the websocket connection's disconnect channel at
	// request admission so resendRequests skips requests already admitted
	// on the active connection.
	disconnect <-chan struct{}
}

// Client represents a Bitcoin RPC client which allows easy access to the
// various RPC methods available on a Bitcoin RPC server.  Each of the wrapper
// functions handle the details of converting the passed and return types to and
// from the underlying JSON types which are required for the JSON-RPC
// invocations
//
// The client provides each RPC in both synchronous (blocking) and asynchronous
// (non-blocking) forms.  The asynchronous forms are based on the concept of
// futures where they return an instance of a type that promises to deliver the
// result of the invocation at some future time.  Invoking the Receive method on
// the returned future will block until the result is available if it's not
// already.
type Client struct {
	id uint64 // atomic, so must stay 64-bit aligned

	// config holds the connection configuration associated with this client.
	config *ConnConfig

	// chainParams holds the params for the chain that this client is using,
	// and is used for many wallet methods.
	chainParams *chaincfg.Params

	// wsConn is the underlying websocket connection when not in HTTP POST
	// mode.
	wsConn *websocket.Conn

	// httpClient is the underlying HTTP client to use when running in HTTP
	// POST mode.
	httpClient *http.Client

	// httpURL is the request URL used for every HTTP POST. It depends only
	// on the configured Host and DisableTLS, both of which are immutable
	// after New, so it is computed once at construction time and reused.
	httpURL string

	// backendVersion is the version of the backend the client is currently
	// connected to. This should be retrieved through GetVersion.
	backendVersionMu sync.Mutex
	backendVersion   BackendVersion

	// mtx is a mutex to protect access to connection related fields.
	mtx sync.Mutex

	// disconnected indicated whether or not the server is disconnected.
	disconnected bool

	// whether or not to batch requests, false unless changed by Batch()
	batch     bool
	batchLock sync.Mutex
	batchList *list.List

	// retryCount holds the number of times the client has tried to
	// reconnect to the RPC server.
	retryCount int64

	// Track command and their response channels by ID.
	requestLock sync.Mutex
	requestMap  map[uint64]*list.Element
	requestList *list.List

	// Notifications.
	ntfnHandlers  *NotificationHandlers
	ntfnStateLock sync.Mutex
	ntfnState     *notificationState

	// Networking infrastructure.
	sendChan        chan []byte
	sendPostChan    chan *jsonRequest
	connEstablished chan struct{}
	disconnect      chan struct{}
	shutdown        chan struct{}
	wg              sync.WaitGroup

	// connWG tracks the active websocket connection's wsInHandler,
	// wsOutHandler, and reconnect reregistration/resend phase so
	// wsReconnectHandler waits for them to exit before starting handlers
	// for a reconnected socket.
	connWG sync.WaitGroup
}

// NextID returns the next id to be used when sending a JSON-RPC message.  This
// ID allows responses to be associated with particular requests per the
// JSON-RPC specification.  Typically the consumer of the client does not need
// to call this function, however, if a custom request is being created and used
// this function should be used to ensure the ID is unique amongst all requests
// being made.
func (c *Client) NextID() uint64 {
	return atomic.AddUint64(&c.id, 1)
}

// addRequest associates the passed jsonRequest with its id.  This allows the
// response from the remote server to be unmarshalled to the appropriate type
// and sent to the specified channel when it is received.  For non-batch
// websocket requests, it also snapshots the active connection's send and
// disconnect channels atomically under requestLock -> mtx and records the
// immutable admission disconnect channel on jReq.
//
// If the client has already begun shutting down, ErrClientShutdown is returned
// and the request is not added.
//
// This function is safe for concurrent access.
func (c *Client) addRequest(jReq *jsonRequest) (chan []byte, <-chan struct{},
	error) {

	c.requestLock.Lock()
	defer c.requestLock.Unlock()

	// A non-blocking read of the shutdown channel with the request lock
	// held avoids adding the request to the client's internal data
	// structures if the client is in the process of shutting down (and
	// has not yet grabbed the request lock), or has finished shutdown
	// already (responding to each outstanding request with
	// ErrClientShutdown).
	select {
	case <-c.shutdown:
		return nil, nil, ErrClientShutdown
	default:
	}

	if !c.batch {
		// Snapshot the active connection's channels atomically with
		// request admission (preserving Shutdown's requestLock -> mtx
		// lock order) so an offline caller paused before sendMessage
		// cannot later write onto a replacement socket and
		// resendRequests does not duplicate fresh post-reconnect calls.
		c.mtx.Lock()
		sendChan := c.sendChan
		disconnect := c.disconnect
		c.mtx.Unlock()

		jReq.disconnect = disconnect
		element := c.requestList.PushBack(jReq)
		c.requestMap[jReq.id] = element
		return sendChan, disconnect, nil
	}

	c.batchLock.Lock()
	element := c.batchList.PushBack(jReq)
	c.batchLock.Unlock()

	c.requestMap[jReq.id] = element
	return nil, nil, nil
}

// removeRequest returns and removes the jsonRequest which contains the response
// channel and original method associated with the passed id or nil if there is
// no association.
//
// This function is safe for concurrent access.
func (c *Client) removeRequest(id uint64) *jsonRequest {
	c.requestLock.Lock()
	defer c.requestLock.Unlock()

	element, ok := c.requestMap[id]
	if !ok {
		return nil
	}

	delete(c.requestMap, id)

	var request *jsonRequest
	if c.batch {
		c.batchLock.Lock()
		request = c.batchList.Remove(element).(*jsonRequest)
		c.batchLock.Unlock()
	} else {
		request = c.requestList.Remove(element).(*jsonRequest)
	}

	return request
}

// removeAllRequests removes all the jsonRequests which contain the response
// channels for outstanding requests.
//
// This function MUST be called with the request lock held.
func (c *Client) removeAllRequests() {
	c.requestMap = make(map[uint64]*list.Element)
	c.requestList.Init()
}

// trackRegisteredNtfns examines the passed command to see if it is one of
// the notification commands and updates the notification state that is used
// to automatically re-establish registered notifications on reconnects.
func (c *Client) trackRegisteredNtfns(cmd interface{}) {
	// Nothing to do if the caller is not interested in notifications.
	if c.ntfnHandlers == nil {
		return
	}

	c.ntfnStateLock.Lock()
	defer c.ntfnStateLock.Unlock()

	switch bcmd := cmd.(type) {
	case *btcjson.NotifyBlocksCmd:
		c.ntfnState.notifyBlocks = true

	case *btcjson.NotifyNewTransactionsCmd:
		if bcmd.Verbose != nil && *bcmd.Verbose {
			c.ntfnState.notifyNewTxVerbose = true
		} else {
			c.ntfnState.notifyNewTx = true

		}

	case *btcjson.NotifySpentCmd:
		for _, op := range bcmd.OutPoints {
			c.ntfnState.notifySpent[op] = struct{}{}
		}

	case *btcjson.NotifyReceivedCmd:
		for _, addr := range bcmd.Addresses {
			c.ntfnState.notifyReceived[addr] = struct{}{}
		}

	case *btcjson.LoadTxFilterCmd:
		c.ntfnState.txFilterLoaded = true
		if bcmd.Reload {
			clear(c.ntfnState.txFilterAddrs)
			clear(c.ntfnState.txFilterOutPoints)
		}
		for _, addr := range bcmd.Addresses {
			c.ntfnState.txFilterAddrs[addr] = struct{}{}
		}
		for _, op := range bcmd.OutPoints {
			c.ntfnState.txFilterOutPoints[op] = struct{}{}
		}
	}
}

// FutureGetBulkResult waits for the responses promised by the future
// and returns them in a channel
type FutureGetBulkResult chan *Response

// Receive waits for the response promised by the future and returns an map
// of results by request id
func (r FutureGetBulkResult) Receive() (BulkResult, error) {
	m := make(BulkResult)
	res, err := ReceiveFuture(r)
	if err != nil {
		return nil, err
	}
	var arr []IndividualBulkResult
	err = json.Unmarshal(res, &arr)
	if err != nil {
		return nil, err
	}

	for _, results := range arr {
		m[results.Id] = results
	}

	return m, nil
}

// IndividualBulkResult represents one result
// from a bulk json rpc api
type IndividualBulkResult struct {
	Result interface{}       `json:"result"`
	Error  *btcjson.RPCError `json:"error"`
	Id     uint64            `json:"id"`
}

type BulkResult = map[uint64]IndividualBulkResult

// inMessage is the first type that an incoming message is unmarshaled
// into. It supports both requests (for notification support) and
// responses.  The partially-unmarshaled message is a notification if
// the embedded ID (from the response) is nil.  Otherwise, it is a
// response.
type inMessage struct {
	ID *float64 `json:"id"`
	*rawNotification
	*rawResponse
}

// rawNotification is a partially-unmarshaled JSON-RPC notification.
type rawNotification struct {
	Method string            `json:"method"`
	Params []json.RawMessage `json:"params"`
}

// rawResponse is a partially-unmarshaled JSON-RPC response.  For this
// to be valid (according to JSON-RPC 1.0 spec), ID may not be nil.
type rawResponse struct {
	Result json.RawMessage   `json:"result"`
	Error  *btcjson.RPCError `json:"error"`
}

// Response is the raw bytes of a JSON-RPC result, or the error if the response
// error object was non-null.
type Response struct {
	result []byte
	err    error
}

// result checks whether the unmarshaled response contains a non-nil error,
// returning an unmarshaled btcjson.RPCError (or an unmarshalling error) if so.
// If the response is not an error, the raw bytes of the request are
// returned for further unmashaling into specific result types.
func (r rawResponse) result() (result []byte, err error) {
	if r.Error != nil {
		return nil, r.Error
	}
	return r.Result, nil
}

// handleMessage is the main handler for incoming notifications and responses.
func (c *Client) handleMessage(msg []byte) {
	// Attempt to unmarshal the message as either a notification or
	// response.
	var in inMessage
	in.rawResponse = new(rawResponse)
	in.rawNotification = new(rawNotification)
	err := json.Unmarshal(msg, &in)
	if err != nil {
		log.Warnf("Remote server sent invalid message: %v", err)
		return
	}

	// JSON-RPC 1.0 notifications are requests with a null id.
	if in.ID == nil {
		ntfn := in.rawNotification
		if ntfn == nil {
			log.Warn("Malformed notification: missing " +
				"method and parameters")
			return
		}
		if ntfn.Method == "" {
			log.Warn("Malformed notification: missing method")
			return
		}
		// params are not optional: nil isn't valid (but len == 0 is)
		if ntfn.Params == nil {
			log.Warn("Malformed notification: missing params")
			return
		}
		// Deliver the notification.
		log.Tracef("Received notification [%s]", in.Method)
		c.handleNotification(in.rawNotification)
		return
	}

	// ensure that in.ID can be converted to an integer without loss of precision
	if *in.ID < 0 || *in.ID != math.Trunc(*in.ID) {
		log.Warn("Malformed response: invalid identifier")
		return
	}

	if in.rawResponse == nil {
		log.Warn("Malformed response: missing result and error")
		return
	}

	id := uint64(*in.ID)
	log.Tracef("Received response for id %d (result %s)", id, in.Result)
	request := c.removeRequest(id)

	// Nothing more to do if there is no request associated with this reply.
	if request == nil || request.responseChan == nil {
		log.Warnf("Received unexpected reply: %s (id %d)", in.Result,
			id)
		return
	}

	// Deliver the response, tracking notification registrations only when
	// the server accepted the command so a rejected request cannot poison
	// reconnect reregistration.
	result, err := in.rawResponse.result()
	if err == nil {
		c.trackRegisteredNtfns(request.cmd)
	}
	request.responseChan <- &Response{result: result, err: err}
}

// shouldLogReadError returns whether or not the passed error, which is expected
// to have come from reading from the websocket connection in wsInHandler,
// should be logged.
func (c *Client) shouldLogReadError(err error) bool {
	// No logging when the connection is being forcibly disconnected.
	select {
	case <-c.shutdown:
		return false
	default:
	}

	// No logging when the connection has been disconnected, including when
	// the server closed it normally with a close frame.
	if err == io.EOF {
		return false
	}
	if websocket.IsCloseError(err, websocket.CloseNormalClosure,
		websocket.CloseGoingAway) {

		return false
	}
	if opErr, ok := err.(*net.OpError); ok && !opErr.Temporary() {
		return false
	}

	return true
}

// finishWSHandler marks one per-connection websocket handler as exited.  The
// final handler for the connection invokes OnClientDisconnected synchronously
// before releasing connWG so wsReconnectHandler cannot dial or activate a
// replacement connection until the disconnect callback completes.
func (c *Client) finishWSHandler(remaining *atomic.Int32) {
	if remaining.Add(-1) == 0 && c.ntfnHandlers != nil &&
		c.ntfnHandlers.OnClientDisconnected != nil {

		c.ntfnHandlers.OnClientDisconnected()
	}
	c.connWG.Done()
	c.wg.Done()
}

// wsInHandler handles all incoming messages for the passed websocket
// connection.  It must be run as a goroutine.
func (c *Client) wsInHandler(wsConn *websocket.Conn, remaining *atomic.Int32) {
out:
	for {
		// Break out of the loop once the shutdown channel has been
		// closed.  Use a non-blocking select here so we fall through
		// otherwise.
		select {
		case <-c.shutdown:
			break out
		default:
		}

		_, msg, err := wsConn.ReadMessage()
		if err != nil {
			// Log the error if it's not due to disconnecting.
			if c.shouldLogReadError(err) {
				log.Errorf("Websocket receive error from "+
					"%s: %v", c.config.Host, err)
			}
			break out
		}
		c.handleMessage(msg)
	}

	// Ensure the connection is closed before releasing connWG so
	// wsReconnectHandler cannot activate a new connection first.
	c.Disconnect()
	c.finishWSHandler(remaining)
	log.Tracef("RPC client input handler done for %s", c.config.Host)
}

// disconnectChan returns a copy of the current disconnect channel.  The channel
// is read protected by the client mutex, and is safe to call while the channel
// is being reassigned during a reconnect.
func (c *Client) disconnectChan() <-chan struct{} {
	c.mtx.Lock()
	ch := c.disconnect
	c.mtx.Unlock()
	return ch
}

// wsOutHandler handles all outgoing messages for the passed websocket
// connection.  It uses a buffered channel to serialize output messages while
// allowing the sender to continue running asynchronously.  It must be run as a
// goroutine.
func (c *Client) wsOutHandler(wsConn *websocket.Conn,
	sendChan <-chan []byte, disconnect <-chan struct{},
	remaining *atomic.Int32) {

out:
	for {
		// Send any messages ready for send until the client is
		// disconnected.
		select {
		case msg := <-sendChan:
			err := wsConn.WriteMessage(websocket.TextMessage, msg)
			if err != nil {
				c.Disconnect()
				break out
			}

		case <-disconnect:
			break out
		}
	}

	// Drain any channels before exiting so nothing is left waiting around
	// to send.
cleanup:
	for {
		select {
		case <-sendChan:
		default:
			break cleanup
		}
	}
	c.finishWSHandler(remaining)
	log.Tracef("RPC client output handler done for %s", c.config.Host)
}

// sendMessage sends the passed JSON to the connected server using the
// connection's websocket send channel.  It is backed by a buffered channel, so
// it will not block until the send channel is full or disconnect closes.
func (c *Client) sendMessage(sendChan chan []byte, disconnect <-chan struct{},
	marshalledJSON []byte) {

	// Unblock if the bound connection disconnects while sendChan is full.
	// If both cases are ready after disconnect, enqueuing into sendChan is
	// harmless because only that retired socket's wsOutHandler reads it.
	select {
	case sendChan <- marshalledJSON:
	case <-disconnect:
		return
	}
}

// reregisterNtfns creates and sends commands needed to re-establish the current
// notification state associated with the client.  It should only be called on
// reconnect by reregisterAndResend.
func (c *Client) reregisterNtfns(sendChan chan []byte,
	disconnect <-chan struct{}) error {

	// Nothing to do if the caller is not interested in notifications.
	if c.ntfnHandlers == nil {
		return nil
	}

	// In order to avoid holding the lock on the notification state for the
	// entire time of the potentially long running RPCs issued below, make a
	// copy of it and work from that.
	//
	// Also, other commands will be running concurrently which could modify
	// the notification state (while not under the lock of course) which
	// also register it with the remote RPC server, so this prevents double
	// registrations.
	c.ntfnStateLock.Lock()
	stateCopy := c.ntfnState.Copy()
	c.ntfnStateLock.Unlock()

	// Reregister loadtxfilter before notifyblocks so the server restores
	// the client's transaction filter before emitting post-reconnect
	// filtered block notifications.  Use reload=false so any concurrent
	// additive LoadTxFilter call on the new socket is preserved while an
	// uninitialized server filter is created fresh.
	hasReconnectFilter := len(stateCopy.reconnectTxFilterAddrs) > 0 ||
		len(stateCopy.reconnectTxFilterOutPoints) > 0
	if stateCopy.txFilterLoaded || hasReconnectFilter {
		for addr := range stateCopy.reconnectTxFilterAddrs {
			stateCopy.txFilterAddrs[addr] = struct{}{}
		}
		addresses := make([]string, 0, len(stateCopy.txFilterAddrs))
		for addr := range stateCopy.txFilterAddrs {
			addresses = append(addresses, addr)
		}

		for op := range stateCopy.reconnectTxFilterOutPoints {
			stateCopy.txFilterOutPoints[op] = struct{}{}
		}
		outpoints := make(
			[]btcjson.OutPoint, 0, len(stateCopy.txFilterOutPoints),
		)
		for op := range stateCopy.txFilterOutPoints {
			outpoints = append(outpoints, op)
		}

		log.Debugf("Reregistering [loadtxfilter] addresses=%d "+
			"outpoints=%d", len(addresses), len(outpoints))
		cmd := btcjson.NewLoadTxFilterCmd(false, addresses, outpoints)
		err := c.sendReconnectCmd(cmd, sendChan, disconnect)
		if err != nil {
			return err
		}
	}

	// Reregister notifyblocks via sendReconnectCmd so disconnects cancel
	// and remove the request.
	if stateCopy.notifyBlocks {
		log.Debugf("Reregistering [notifyblocks]")
		cmd := btcjson.NewNotifyBlocksCmd()
		err := c.sendReconnectCmd(cmd, sendChan, disconnect)
		if err != nil {
			return err
		}
	}

	// Reregister notifynewtransactions via sendReconnectCmd so disconnects
	// cancel the wait cleanly.
	if stateCopy.notifyNewTx || stateCopy.notifyNewTxVerbose {
		log.Debugf("Reregistering [notifynewtransactions] (verbose=%v)",
			stateCopy.notifyNewTxVerbose)
		cmd := btcjson.NewNotifyNewTransactionsCmd(
			&stateCopy.notifyNewTxVerbose,
		)
		err := c.sendReconnectCmd(cmd, sendChan, disconnect)
		if err != nil {
			return err
		}
	}

	// Reregister the combination of all previously registered notifyspent
	// outpoints in one command if needed.
	nslen := len(stateCopy.notifySpent)
	if nslen > 0 {
		outpoints := make([]btcjson.OutPoint, 0, nslen)
		for op := range stateCopy.notifySpent {
			outpoints = append(outpoints, op)
		}
		log.Debugf("Reregistering [notifyspent] outpoints: %v", outpoints)
		err := c.notifySpentInternal(outpoints, sendChan, disconnect)
		if err != nil {
			return err
		}
	}

	// Reregister the combination of all previously registered
	// notifyreceived addresses in one command if needed.
	nrlen := len(stateCopy.notifyReceived)
	if nrlen > 0 {
		addresses := make([]string, 0, nrlen)
		for addr := range stateCopy.notifyReceived {
			addresses = append(addresses, addr)
		}
		log.Debugf("Reregistering [notifyreceived] addresses: %v", addresses)
		err := c.notifyReceivedInternal(addresses, sendChan, disconnect)
		if err != nil {
			return err
		}
	}

	return nil
}

// ignoreResends is a set of all methods for requests that are "long running"
// are not be reissued by the client on reconnect.
var ignoreResends = map[string]struct{}{
	"rescan": {},
}

// reregisterAndResend re-establishes notifications and resends pending
// requests from prior connections, returning true if still active.
func (c *Client) reregisterAndResend(sendChan chan []byte,
	disconnect <-chan struct{}) bool {

	// Set the notification state back up.  If anything goes wrong while
	// this connection is still active, disconnect the client to retry.
	if err := c.reregisterNtfns(sendChan, disconnect); err != nil {
		select {
		case <-disconnect:
			return false
		case <-c.shutdown:
			return false
		default:
		}
		log.Warnf("Unable to re-establish notification state: %v", err)
		c.Disconnect()
		return false
	}

	// Since it's possible to block on send and more requests might be
	// added by the caller while resending, make a copy of all of the
	// requests that need to be resent now and work from the copy.  Check
	// disconnect and shutdown under requestLock before scanning so an
	// already-dropped reconnect skips pruning and resending.
	c.requestLock.Lock()
	select {
	case <-disconnect:
		c.requestLock.Unlock()
		return false
	case <-c.shutdown:
		c.requestLock.Unlock()
		return false
	default:
	}

	resendReqs := make([]*jsonRequest, 0, c.requestList.Len())
	var nextElem *list.Element
	for e := c.requestList.Front(); e != nil; e = nextElem {
		nextElem = e.Next()

		jReq := e.Value.(*jsonRequest)
		if jReq.disconnect == disconnect {
			// Skip requests already admitted on this active
			// connection so fresh post-reconnect RPCs (including
			// ignoreResends methods such as rescan) are neither
			// pruned nor resent a second time.
			continue
		}
		if _, ok := ignoreResends[jReq.method]; ok {
			// If a request is not sent on reconnect, remove it
			// from the request structures, since no reply is
			// expected.
			delete(c.requestMap, jReq.id)
			c.requestList.Remove(e)
		} else {
			resendReqs = append(resendReqs, jReq)
		}
	}
	c.requestLock.Unlock()

	for _, jReq := range resendReqs {
		// Stop resending commands if this connection disconnected or
		// the client is shutting down.
		select {
		case <-disconnect:
			return false
		case <-c.shutdown:
			return false
		default:
		}

		log.Tracef("Sending command [%s] with id %d", jReq.method,
			jReq.id)
		c.sendMessage(sendChan, disconnect, jReq.marshalledJSON)
	}

	// Report active status only if this connection is still active and
	// shutdown has not started.
	select {
	case <-disconnect:
		return false
	case <-c.shutdown:
		return false
	default:
	}

	return true
}

// resendRequests drains reregistration and resends inside connWG and remaining
// before releasing connWG and invoking OnClientConnected on c.wg so blocking
// RPCs in OnClientConnected cannot deadlock reconnect.
func (c *Client) resendRequests(sendChan chan []byte,
	disconnect <-chan struct{}, remaining *atomic.Int32) {

	connected := c.reregisterAndResend(sendChan, disconnect)

	// Track OnClientConnected on c.wg before releasing connWG so shutdown
	// waits for it while reconnect does not block on the callback.
	notifyConnected := connected && c.ntfnHandlers != nil &&
		c.ntfnHandlers.OnClientConnected != nil
	if notifyConnected {
		c.wg.Add(1)
	}
	c.finishWSHandler(remaining)

	if !notifyConnected {
		return
	}
	defer c.wg.Done()

	// Skip callback if disconnect or shutdown raced with finishWSHandler.
	select {
	case <-disconnect:
		return
	case <-c.shutdown:
		return
	default:
	}

	c.ntfnHandlers.OnClientConnected()
}

// wsReconnectHandler listens for client disconnects and automatically tries
// to reconnect with retry interval that scales based on the number of retries.
// It also resends any commands that had not completed when the client
// disconnected so the disconnect/reconnect process is largely transparent to
// the caller.  This function is not run when the DisableAutoReconnect config
// options is set.
//
// This function must be run as a goroutine.
func (c *Client) wsReconnectHandler() {
	ctx, cancel := c.shutdownContext()
	defer cancel()

out:
	for {
		select {
		case <-c.disconnectChan():
			// Wait for the previous connection's input and output
			// handlers to exit before reconnecting so stale
			// notification callbacks cannot run after the new
			// socket starts and the old output handler cannot
			// drain messages queued for the new socket.
			c.connWG.Wait()

		case <-c.shutdown:
			break out
		}

	reconnect:
		for {
			select {
			case <-c.shutdown:
				break out
			default:
			}

			wsConn, err := dial(ctx, c.config)
			if err != nil {
				// Don't report a dial that the shutdown
				// interrupted as a failure to be retried.
				select {
				case <-c.shutdown:
					break out
				default:
				}

				c.retryCount++
				log.Infof("Failed to connect to %s: %v",
					c.config.Host, err)

				// Scale the retry interval by the number of
				// retries so there is a backoff up to a max
				// of 1 minute.
				scaledInterval := connectionRetryInterval.Nanoseconds() * c.retryCount
				scaledDuration := time.Duration(scaledInterval)
				if scaledDuration > time.Minute {
					scaledDuration = time.Minute
				}
				log.Infof("Retrying connection to %s in "+
					"%s", c.config.Host, scaledDuration)
				select {
				case <-time.After(scaledDuration):
				case <-c.shutdown:
					break out
				}
				continue reconnect
			}

			log.Infof("Reestablished connection to RPC server %s",
				c.config.Host)

			// Reset the version in case the backend was
			// disconnected due to an upgrade.
			c.backendVersionMu.Lock()
			c.backendVersion = nil
			c.backendVersionMu.Unlock()

			// Reset the connection state and start the new
			// connection's handlers atomically under c.mtx while
			// honoring any concurrent shutdown.
			c.mtx.Lock()
			select {
			case <-c.shutdown:
				c.mtx.Unlock()
				_ = wsConn.Close()
				break out
			default:
			}
			c.wsConn = wsConn
			c.retryCount = 0

			// Allocate fresh send and disconnect channels and start
			// input, output, and reconnect resend handlers under
			// c.mtx.
			c.sendChan = make(chan []byte, sendBufferSize)
			c.disconnect = make(chan struct{})
			c.disconnected = false
			c.start(false)
			c.mtx.Unlock()

			// Break out of the reconnect loop back to wait for
			// disconnect again.
			break reconnect
		}
	}
	c.wg.Done()
	log.Tracef("RPC client reconnect handler done for %s", c.config.Host)
}

// handleSendPostMessage handles performing the passed HTTP request, reading the
// result, unmarshalling it, and delivering the unmarshalled result to the
// provided response channel.
func (c *Client) handleSendPostMessage(ctx context.Context, jReq *jsonRequest) {
	c.sendPostRequestAndRespond(ctx, jReq, sendPostRequestTries)
}

// sendPostRequestWithRetry performs HTTP POST retries and decodes the response
// result. It returns the raw transport error so callers can decide how to map
// shutdown-driven cancellation.
func sendPostRequestWithRetry(ctx context.Context, jReq *jsonRequest,
	tries int, httpClient *http.Client, config *ConnConfig,
	httpURL string, batch bool) ([]byte, error) {

	var (
		lastErr      error
		backoff      time.Duration
		httpResponse *http.Response
		err          error
	)

retryloop:
	for i := 0; i < tries; i++ {
		var httpReq *http.Request

		bodyReader := bytes.NewReader(jReq.marshalledJSON)
		httpReq, err = http.NewRequestWithContext(
			ctx, "POST", httpURL, bodyReader,
		)
		if err != nil {
			return nil, err
		}
		httpReq.Close = true
		httpReq.Header.Set("Content-Type", "application/json")
		for key, value := range config.ExtraHeaders {
			httpReq.Header.Set(key, value)
		}

		// Configure generated basic access authorization.
		if !config.DisableAuth {
			user, pass, authErr := config.getAuth()
			if authErr != nil {
				return nil, authErr
			}
			httpReq.SetBasicAuth(user, pass)
		}

		httpResponse, err = httpClient.Do(httpReq)

		// Quit the retry loop on success or if we can't retry anymore.
		if err == nil || i == tries-1 {
			break
		}

		// Save the last error for the case where we backoff further,
		// retry and get an invalid response but no error. If this
		// happens the saved last error will be used to enrich the error
		// message that we pass back to the caller.
		lastErr = err

		// Backoff sleep otherwise.
		backoff = requestRetryInterval * time.Duration(i+1)
		if backoff > time.Minute {
			backoff = time.Minute
		}
		log.Debugf("Failed command [%s] with id %d attempt %d."+
			" Retrying in %v... \n", jReq.method, jReq.id,
			i, backoff)

		select {
		case <-time.After(backoff):

		case <-ctx.Done():
			// Stop retrying as soon as shutdown cancels the request context.
			err = ctx.Err()
			break retryloop
		}
	}
	if err != nil {
		return nil, err
	}

	// We still want to return an error if for any reason the response
	// remains empty.
	if httpResponse == nil {
		return nil, fmt.Errorf("invalid http POST response (nil), "+
			"method: %s, id: %d, last error=%v",
			jReq.method, jReq.id, lastErr)
	}

	// Read the raw bytes and close the response.
	respBytes, err := io.ReadAll(httpResponse.Body)
	httpResponse.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("error reading json reply: %w", err)
	}

	// Try to unmarshal the response as a regular JSON-RPC response.
	var resp rawResponse
	var batchResponse json.RawMessage
	if batch {
		err = json.Unmarshal(respBytes, &batchResponse)
	} else {
		err = json.Unmarshal(respBytes, &resp)
	}
	if err != nil {
		// When the response itself isn't a valid JSON-RPC response
		// return an error which includes the HTTP status code and raw
		// response bytes.
		return nil, fmt.Errorf("status code: %d, response: %q",
			httpResponse.StatusCode, string(respBytes))
	}

	if batch {
		// Errors must be dealt with downstream since a whole request
		// cannot "error out" other than through the status code error
		// handled above.
		return batchResponse, nil
	}

	return resp.result()
}

// sendPostRequestAndRespond runs the retrying POST path and sends the final
// result to the waiting response channel.
func (c *Client) sendPostRequestAndRespond(ctx context.Context,
	jReq *jsonRequest, tries int) {

	res, err := sendPostRequestWithRetry(
		ctx, jReq, tries, c.httpClient, c.config, c.httpURL, c.batch,
	)

	// Preserve the client contract that shutdown-related cancellations surface
	// as ErrClientShutdown, even when the transport reports context.Canceled.
	if errors.Is(err, context.Canceled) &&
		errors.Is(context.Cause(ctx), ErrClientShutdown) {

		err = ErrClientShutdown
	}

	jReq.responseChan <- &Response{
		result: res,
		err:    err,
	}
}

// sendPostHandler handles all outgoing messages when the client is running
// in HTTP POST mode.  It uses a buffered channel to serialize output messages
// while allowing the sender to continue running asynchronously.  It must be run
// as a goroutine.
func (c *Client) sendPostHandler(ctx context.Context) {
out:
	for {
		// Send any messages ready for send until the shutdown channel
		// is closed.
		select {
		case jReq := <-c.sendPostChan:
			c.handleSendPostMessage(ctx, jReq)

		case <-ctx.Done():
			break out
		}
	}

	err := context.Cause(ctx)

	// Drain any wait channels before exiting so nothing is left waiting
	// around to send.
cleanup:
	for {
		select {
		case jReq := <-c.sendPostChan:
			jReq.responseChan <- &Response{result: nil, err: err}

		default:
			break cleanup
		}
	}
	c.wg.Done()
	log.Tracef("RPC client send handler done for %s", c.config.Host)
}

// sendPostRequest sends the passed HTTP request to the RPC server using the
// HTTP client associated with the client.  It is backed by a buffered channel,
// so it will not block until the send channel is full.
func (c *Client) sendPostRequest(jReq *jsonRequest) {
	// Prefer shutdown when it is already closed so this path is
	// deterministic. This mirrors addRequest and avoids post-shutdown
	// enqueueing.
	select {
	case <-c.shutdown:
		jReq.responseChan <- &Response{
			result: nil,
			err:    ErrClientShutdown,
		}

		return

	default:
	}

	// Normal path: either enqueue, or fail if shutdown closes in the race
	// window after the guard above.
	select {
	case c.sendPostChan <- jReq:
		log.Tracef("Sent command [%s] with id %d", jReq.method, jReq.id)

	case <-c.shutdown:
		jReq.responseChan <- &Response{
			result: nil,
			err:    ErrClientShutdown,
		}
	}
}

// newFutureError returns a new future result channel that already has the
// passed error waitin on the channel with the reply set to nil.  This is useful
// to easily return errors from the various Async functions.
func newFutureError(err error) chan *Response {
	responseChan := make(chan *Response, 1)
	responseChan <- &Response{err: err}
	return responseChan
}

// Expose newFutureError for developer usage when creating custom commands.
func NewFutureError(err error) chan *Response {
	return newFutureError(err)
}

// ReceiveFuture receives from the passed futureResult channel to extract a
// reply or any errors.  The examined errors include an error in the
// futureResult and the error in the reply from the server.  This will block
// until the result is available on the passed channel.
func ReceiveFuture(f chan *Response) ([]byte, error) {
	// Wait for a response on the returned channel.
	r := <-f
	return r.result, r.err
}

// sendRequest sends the passed json request to the associated server using the
// provided response channel for the reply.  It handles both websocket and HTTP
// POST mode depending on the configuration of the client.
func (c *Client) sendRequest(jReq *jsonRequest) {
	// Choose which marshal and send function to use depending on whether
	// the client running in HTTP POST mode or not.  When running in HTTP
	// POST mode, the command is issued via an HTTP client.  Otherwise,
	// the command is issued via the asynchronous websocket channels.
	if c.config.HTTPPostMode {
		if c.batch {
			if _, _, err := c.addRequest(jReq); err != nil {
				log.Warn(err)
			}
		} else {
			c.sendPostRequest(jReq)
		}
		return
	}

	// Check whether the websocket connection has never been established,
	// in which case the handler goroutines are not running.
	select {
	case <-c.connEstablished:
	default:
		jReq.responseChan <- &Response{err: ErrClientNotConnected}
		return
	}

	// Add the request to the internal tracking map so the response from the
	// remote server can be properly detected and routed to the response
	// channel, binding the active connection's channels at admission.
	sendChan, disconnect, err := c.addRequest(jReq)
	if err != nil {
		jReq.responseChan <- &Response{err: err}
		return
	}
	log.Tracef("Sending command [%s] with id %d", jReq.method, jReq.id)
	c.sendMessage(sendChan, disconnect, jReq.marshalledJSON)
}

// SendCmd sends the passed command to the associated server and returns a
// response channel on which the reply will be delivered at some point in the
// future.  It handles both websocket and HTTP POST mode depending on the
// configuration of the client.
func (c *Client) SendCmd(cmd interface{}) chan *Response {
	rpcVersion := btcjson.RpcVersion1
	if c.batch {
		rpcVersion = btcjson.RpcVersion2
	}
	// Get the method associated with the command.
	method, err := btcjson.CmdMethod(cmd)
	if err != nil {
		return newFutureError(err)
	}

	// Marshal the command.
	id := c.NextID()
	marshalledJSON, err := btcjson.MarshalCmd(rpcVersion, id, cmd)
	if err != nil {
		return newFutureError(err)
	}

	// Generate the request and send it along with a channel to respond on.
	responseChan := make(chan *Response, 1)
	jReq := &jsonRequest{
		id:             id,
		method:         method,
		cmd:            cmd,
		marshalledJSON: marshalledJSON,
		responseChan:   responseChan,
	}

	c.sendRequest(jReq)

	return responseChan
}

// sendReconnectCmd sends an internal reconnect reregistration command on the
// passed connection channels without tracking it back into notificationState.
// If disconnect or c.shutdown closes before the reply arrives, it removes the
// abandoned request and returns immediately.
func (c *Client) sendReconnectCmd(cmd interface{}, sendChan chan []byte,
	disconnect <-chan struct{}) error {

	select {
	case <-disconnect:
		return ErrClientDisconnect
	case <-c.shutdown:
		return ErrClientShutdown
	default:
	}

	method, err := btcjson.CmdMethod(cmd)
	if err != nil {
		return err
	}

	id := c.NextID()
	marshalledJSON, err := btcjson.MarshalCmd(btcjson.RpcVersion1, id, cmd)
	if err != nil {
		return err
	}

	responseChan := make(chan *Response, 1)
	jReq := &jsonRequest{
		id:             id,
		method:         method,
		marshalledJSON: marshalledJSON,
		responseChan:   responseChan,
	}
	if _, _, err := c.addRequest(jReq); err != nil {
		return err
	}
	c.sendMessage(sendChan, disconnect, marshalledJSON)

	select {
	case resp := <-responseChan:
		return resp.err
	case <-disconnect:
		c.removeRequest(id)
		return ErrClientDisconnect
	case <-c.shutdown:
		c.removeRequest(id)
		return ErrClientShutdown
	}
}

// sendCmdAndWait sends the passed command to the associated server, waits
// for the reply, and returns the result from it.  It will return the error
// field in the reply if there is one.
func (c *Client) sendCmdAndWait(cmd interface{}) (interface{}, error) {
	// Marshal the command to JSON-RPC, send it to the connected server, and
	// wait for a response on the returned channel.
	return ReceiveFuture(c.SendCmd(cmd))
}

// Disconnected returns whether or not the server is disconnected.  If a
// websocket client was created but never connected, this also returns false.
func (c *Client) Disconnected() bool {
	c.mtx.Lock()
	defer c.mtx.Unlock()

	select {
	case <-c.connEstablished:
		return c.disconnected
	default:
		return false
	}
}

// doDisconnect disconnects the websocket associated with the client if it
// hasn't already been disconnected.  It will return false if the disconnect is
// not needed or the client is running in HTTP POST mode.
//
// This function is safe for concurrent access.
func (c *Client) doDisconnect() bool {
	if c.config.HTTPPostMode {
		return false
	}

	c.mtx.Lock()
	defer c.mtx.Unlock()

	// Nothing to do if already disconnected.
	if c.disconnected {
		return false
	}

	log.Tracef("Disconnecting RPC client %s", c.config.Host)
	close(c.disconnect)
	if c.wsConn != nil {
		c.wsConn.Close()
	}
	c.disconnected = true
	return true
}

// doShutdown closes the shutdown channel and logs the shutdown unless shutdown
// is already in progress.  It will return false if the shutdown is not needed.
//
// This function is safe for concurrent access.
func (c *Client) doShutdown() bool {
	// Ignore the shutdown request if the client is already in the process
	// of shutting down or already shutdown.
	select {
	case <-c.shutdown:
		return false
	default:
	}

	log.Tracef("Shutting down RPC client %s", c.config.Host)
	close(c.shutdown)
	return true
}

// shutdownContext returns a context that is canceled once the client shuts
// down.  The returned function must be called to release its resources.
func (c *Client) shutdownContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		select {
		case <-c.shutdown:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// Disconnect disconnects the current websocket associated with the client.  The
// connection will automatically be re-established unless the client was
// created with the DisableAutoReconnect flag.
//
// This function has no effect when the client is running in HTTP POST mode.
func (c *Client) Disconnect() {
	// Nothing to do if already disconnected or running in HTTP POST mode.
	if !c.doDisconnect() {
		return
	}

	c.requestLock.Lock()
	defer c.requestLock.Unlock()

	// When operating without auto reconnect, send errors to any pending
	// requests and shutdown the client.
	if c.config.DisableAutoReconnect {
		for e := c.requestList.Front(); e != nil; e = e.Next() {
			req := e.Value.(*jsonRequest)
			req.responseChan <- &Response{
				result: nil,
				err:    ErrClientDisconnect,
			}
		}
		c.removeAllRequests()
		c.doShutdown()
	}
}

// Shutdown shuts down the client by disconnecting any connections associated
// with the client and, when automatic reconnect is enabled, preventing future
// attempts to reconnect.  It also stops all goroutines.
func (c *Client) Shutdown() {
	// Do the shutdown under the request lock to prevent clients from
	// adding new requests while the client shutdown process is initiated.
	c.requestLock.Lock()
	defer c.requestLock.Unlock()

	// Ignore the shutdown request if the client is already in the process
	// of shutting down or already shutdown.
	if !c.doShutdown() {
		return
	}

	// Send the ErrClientShutdown error to any pending requests.
	for e := c.requestList.Front(); e != nil; e = e.Next() {
		req := e.Value.(*jsonRequest)
		req.responseChan <- &Response{
			result: nil,
			err:    ErrClientShutdown,
		}
	}
	c.removeAllRequests()

	// Disconnect the client if needed.
	c.doDisconnect()
}

// start begins processing input and output messages.  When notifyConnected is
// true, OnClientConnected is launched asynchronously; on automatic reconnects,
// resendRequests invokes OnClientConnected after reregisterNtfns completes.
func (c *Client) start(notifyConnected bool) {
	log.Tracef("Starting RPC client %s", c.config.Host)

	// Start the I/O processing handlers depending on whether the client is
	// in HTTP POST mode or the default websocket mode.
	if c.config.HTTPPostMode {
		ctx, cancel := context.WithCancelCause(context.Background())
		c.wg.Add(1)
		go c.sendPostHandler(ctx)
		go func() {
			<-c.shutdown
			cancel(ErrClientShutdown)
		}()
	} else {
		wsConn := c.wsConn
		sendChan := c.sendChan
		disconnect := c.disconnect
		var remaining atomic.Int32
		if notifyConnected {
			// Initial sockets track wsIn/wsOut in connWG and run
			// OnClientConnected asynchronously on c.wg.
			remaining.Store(2)
			c.wg.Add(3)
			c.connWG.Add(2)
			go func() {
				if c.ntfnHandlers != nil {
					if c.ntfnHandlers.OnClientConnected != nil {
						c.ntfnHandlers.OnClientConnected()
					}
				}
				c.wg.Done()
			}()
		} else {
			// Reconnects also track resendRequests in connWG and
			// remaining until before OnClientConnected.
			remaining.Store(3)
			c.wg.Add(3)
			c.connWG.Add(3)
			go c.resendRequests(sendChan, disconnect, &remaining)
		}
		go c.wsInHandler(wsConn, &remaining)
		go c.wsOutHandler(wsConn, sendChan, disconnect, &remaining)
	}
}

// WaitForShutdown blocks until the client goroutines are stopped and the
// connection is closed.
func (c *Client) WaitForShutdown() {
	c.wg.Wait()
}

// ConnConfig describes the connection configuration parameters for the client.
// This
type ConnConfig struct {
	// Host is the IP address and port of the RPC server you want to connect
	// to.
	Host string

	// Endpoint is the websocket endpoint on the RPC server.  This is
	// typically "ws".
	Endpoint string

	// User is the username to use to authenticate to the RPC server.
	User string

	// Pass is the passphrase to use to authenticate to the RPC server.
	Pass string

	// CookiePath is the path to a cookie file containing the username and
	// passphrase to use to authenticate to the RPC server.  It is used
	// instead of User and Pass if non-empty.
	CookiePath string

	cookieLastCheckTime time.Time
	cookieLastModTime   time.Time
	cookieLastUser      string
	cookieLastPass      string
	cookieLastErr       error

	// Params is the string representing the network that the server
	// is running. If there is no parameter set in the config, then
	// mainnet will be used by default.
	Params string

	// DisableTLS specifies whether transport layer security should be
	// disabled.  It is recommended to always use TLS if the RPC server
	// supports it as otherwise your username and password is sent across
	// the wire in cleartext.
	DisableTLS bool

	// Certificates are the bytes for a PEM-encoded certificate chain used
	// for the TLS connection.  It has no effect if the DisableTLS parameter
	// is true.
	Certificates []byte

	// Proxy specifies to connect through a SOCKS 5 proxy server.  It may
	// be an empty string if a proxy is not required.
	Proxy string

	// ProxyUser is an optional username to use for the proxy server if it
	// requires authentication.  It has no effect if the Proxy parameter
	// is not set.
	ProxyUser string

	// ProxyPass is an optional password to use for the proxy server if it
	// requires authentication.  It has no effect if the Proxy parameter
	// is not set.
	ProxyPass string

	// DisableAutoReconnect specifies the client should not automatically
	// try to reconnect to the server when it has been disconnected.
	DisableAutoReconnect bool

	// DisableConnectOnNew specifies that a websocket client connection
	// should not be tried when creating the client with New.  Instead, the
	// client is created and returned unconnected, and Connect must be
	// called manually.
	DisableConnectOnNew bool

	// HTTPPostMode instructs the client to run using multiple independent
	// connections issuing HTTP POST requests instead of using the default
	// of websockets.  Websockets are generally preferred as some of the
	// features of the client such notifications only work with websockets,
	// however, not all servers support the websocket extensions, so this
	// flag can be set to true to use basic HTTP POST requests instead.
	HTTPPostMode bool

	// ExtraHeaders specifies the extra headers when perform request. It's
	// useful when RPC provider need customized headers.
	ExtraHeaders map[string]string

	// EnableBCInfoHacks is an option provided to enable compatibility hacks
	// when connecting to blockchain.info RPC server
	EnableBCInfoHacks bool

	// DisableAuth instructs the client to skip generating a Basic
	// Authorization header for RPC requests. Caller-provided Authorization
	// values in ExtraHeaders are still sent.
	DisableAuth bool

	// netDialContext, if set, opens the network connection of a websocket
	// instead of the default dialer. Tests use it to connect over in-memory
	// pipes.
	netDialContext func(ctx context.Context, network,
		addr string) (net.Conn, error)
}

// getAuth returns the username and passphrase that will actually be used for
// this connection.  This will be the result of checking the cookie if a cookie
// path is configured; if not, it will be the user-configured username and
// passphrase.
func (config *ConnConfig) getAuth() (username, passphrase string, err error) {
	// Try username+passphrase auth first.
	if config.Pass != "" {
		return config.User, config.Pass, nil
	}

	// If no username or passphrase is set, try cookie auth.
	return config.retrieveCookie()
}

// retrieveCookie returns the cookie username and passphrase.
func (config *ConnConfig) retrieveCookie() (username, passphrase string, err error) {
	if !config.cookieLastCheckTime.IsZero() && time.Now().Before(config.cookieLastCheckTime.Add(30*time.Second)) {
		return config.cookieLastUser, config.cookieLastPass, config.cookieLastErr
	}

	config.cookieLastCheckTime = time.Now()

	st, err := os.Stat(config.CookiePath)
	if err != nil {
		config.cookieLastErr = err
		return config.cookieLastUser, config.cookieLastPass, config.cookieLastErr
	}

	modTime := st.ModTime()
	if !modTime.Equal(config.cookieLastModTime) {
		config.cookieLastModTime = modTime
		config.cookieLastUser, config.cookieLastPass, config.cookieLastErr = readCookieFile(config.CookiePath)
	}

	return config.cookieLastUser, config.cookieLastPass, config.cookieLastErr
}

// newHTTPClient returns a new http client that is configured according to the
// proxy and TLS settings in the associated connection configuration.
func newHTTPClient(config *ConnConfig) (*http.Client, error) {
	// Set proxy function if there is a proxy configured.
	var proxyFunc func(*http.Request) (*url.URL, error)
	if config.Proxy != "" {
		proxyURL, err := url.Parse(config.Proxy)
		if err != nil {
			return nil, err
		}
		proxyFunc = http.ProxyURL(proxyURL)
	}

	// Configure TLS if needed.
	var tlsConfig *tls.Config
	if !config.DisableTLS {
		if len(config.Certificates) > 0 {
			pool := x509.NewCertPool()
			pool.AppendCertsFromPEM(config.Certificates)
			tlsConfig = &tls.Config{
				RootCAs: pool,
			}
		}
	}

	parsedDialAddr, err := ParseAddressString(config.Host)
	if err != nil {
		return nil, err
	}
	client := http.Client{
		Transport: &http.Transport{
			Proxy:           proxyFunc,
			TLSClientConfig: tlsConfig,
			DialContext: func(ctx context.Context, _,
				_ string) (net.Conn, error) {
				d := &net.Dialer{}
				return d.DialContext(
					ctx,
					parsedDialAddr.Network(),
					parsedDialAddr.String(),
				)
			},
		},
		Timeout: defaultHTTPTimeout,
	}

	return &client, nil
}

// httpURL returns the URL for HTTP POST requests. The Unix-socket case
// returns a placeholder, since the path is dialed by the Transport's
// DialContext. config.Host is not validated here, because newHTTPClient
// already validates it via ParseAddressString.
func (config *ConnConfig) httpURL() string {
	protocol := "http"
	if !config.DisableTLS {
		protocol = "https"
	}

	if strings.HasPrefix(config.Host, "unix://") ||
		strings.HasPrefix(config.Host, "unixpacket://") {

		return protocol + "://unix"
	}

	return protocol + "://" + config.Host
}

// dial opens a websocket connection using the passed connection configuration
// details.
func dial(ctx context.Context, config *ConnConfig) (*websocket.Conn, error) {
	// Setup TLS if not disabled.
	var tlsConfig *tls.Config
	var scheme = "ws"
	if !config.DisableTLS {
		tlsConfig = &tls.Config{
			MinVersion: tls.VersionTLS12,
		}
		if len(config.Certificates) > 0 {
			pool := x509.NewCertPool()
			pool.AppendCertsFromPEM(config.Certificates)
			tlsConfig.RootCAs = pool
		}
		scheme = "wss"
	}

	// Create a websocket dialer that will be used to make the connection.
	// It is modified by the proxy setting below as needed.
	// The handshake timeout keeps a server that stalls the handshake from
	// hanging the dial.
	dialer := websocket.Dialer{
		NetDialContext:   config.netDialContext,
		TLSClientConfig:  tlsConfig,
		HandshakeTimeout: defaultHTTPTimeout,
	}

	// Setup the proxy if one is configured.
	if config.Proxy != "" {
		proxy := &socks.Proxy{
			Addr:     config.Proxy,
			Username: config.ProxyUser,
			Password: config.ProxyPass,
		}
		dialer.NetDialContext = proxy.DialContext
	}

	// The dialer only uses the context to open the connection and for the
	// TLS handshake, so close the connection to interrupt the websocket
	// handshake when the context is canceled.
	netDial := dialer.NetDialContext
	if netDial == nil {
		netDial = new(net.Dialer).DialContext
	}
	stopClose := func() bool { return true }
	dialer.NetDialContext = func(dialCtx context.Context, network,
		addr string) (net.Conn, error) {

		conn, err := netDial(dialCtx, network, addr)
		if err != nil {
			return nil, err
		}
		stopClose = context.AfterFunc(ctx, func() {
			_ = conn.Close()
		})
		return conn, nil
	}

	// Configure generated basic access authorization. Caller-provided
	// headers are added independently below.
	requestHeader := make(http.Header)
	if !config.DisableAuth {
		user, pass, err := config.getAuth()
		if err != nil {
			return nil, err
		}
		login := user + ":" + pass
		auth := "Basic " + base64.StdEncoding.EncodeToString([]byte(login))
		requestHeader.Add("Authorization", auth)
	}
	for key, value := range config.ExtraHeaders {
		requestHeader.Add(key, value)
	}

	// Dial the connection.
	url := fmt.Sprintf("%s://%s/%s", scheme, config.Host, config.Endpoint)
	wsConn, resp, err := dialer.DialContext(ctx, url, requestHeader)
	if !stopClose() {
		// The context was canceled, so the connection is closed even if
		// the handshake succeeded.
		return nil, ctx.Err()
	}
	if err != nil {
		if err != websocket.ErrBadHandshake || resp == nil {
			return nil, err
		}

		// Detect HTTP authentication error status codes.
		if resp.StatusCode == http.StatusUnauthorized ||
			resp.StatusCode == http.StatusForbidden {
			return nil, ErrInvalidAuth
		}

		// The connection was authenticated and the status response was
		// ok, but the websocket handshake still failed, so the endpoint
		// is invalid in some way.
		if resp.StatusCode == http.StatusOK {
			return nil, ErrInvalidEndpoint
		}

		// Return the status text from the server if none of the special
		// cases above apply.
		return nil, errors.New(resp.Status)
	}
	return wsConn, nil
}

// New creates a new RPC client based on the provided connection configuration
// details.  The notification handlers parameter may be nil if you are not
// interested in receiving notifications and will be ignored if the
// configuration is set to run in HTTP POST mode.
func New(config *ConnConfig, ntfnHandlers *NotificationHandlers) (*Client, error) {
	// Either open a websocket connection or create an HTTP client depending
	// on the HTTP POST mode.  Also, set the notification handlers to nil
	// when running in HTTP POST mode.
	var wsConn *websocket.Conn
	var httpClient *http.Client
	var httpURL string
	connEstablished := make(chan struct{})
	var start bool
	if config.HTTPPostMode {
		ntfnHandlers = nil
		start = true

		var err error
		httpClient, err = newHTTPClient(config)
		if err != nil {
			return nil, err
		}
		httpURL = config.httpURL()
	} else {
		if !config.DisableConnectOnNew {
			var err error
			wsConn, err = dial(context.Background(), config)
			if err != nil {
				return nil, err
			}
			start = true
		}
	}

	client := &Client{
		config:          config,
		wsConn:          wsConn,
		httpClient:      httpClient,
		httpURL:         httpURL,
		requestMap:      make(map[uint64]*list.Element),
		requestList:     list.New(),
		batch:           false,
		batchList:       list.New(),
		ntfnHandlers:    ntfnHandlers,
		ntfnState:       newNotificationState(),
		sendChan:        make(chan []byte, sendBufferSize),
		sendPostChan:    make(chan *jsonRequest, sendPostBufferSize),
		connEstablished: connEstablished,
		disconnect:      make(chan struct{}),
		shutdown:        make(chan struct{}),
	}

	// Default network is mainnet, no parameters are necessary but if mainnet
	// is specified it will be the param
	switch config.Params {
	case "":
		fallthrough
	case chaincfg.MainNetParams.Name:
		client.chainParams = &chaincfg.MainNetParams
	case chaincfg.TestNet3Params.Name:
		client.chainParams = &chaincfg.TestNet3Params
	case chaincfg.TestNet4Params.Name:
		client.chainParams = &chaincfg.TestNet4Params
	case chaincfg.RegressionNetParams.Name:
		client.chainParams = &chaincfg.RegressionNetParams
	case chaincfg.SigNetParams.Name:
		client.chainParams = &chaincfg.SigNetParams
	case chaincfg.SimNetParams.Name:
		client.chainParams = &chaincfg.SimNetParams
	default:
		return nil, fmt.Errorf("rpcclient.New: Unknown chain %s", config.Params)
	}

	if start {
		log.Infof("Established connection to RPC server %s",
			config.Host)
		close(connEstablished)
		client.start(true)
		if !client.config.HTTPPostMode && !client.config.DisableAutoReconnect {
			client.wg.Add(1)
			go client.wsReconnectHandler()
		}
	}

	return client, nil
}

// Batch is a factory that creates a client able to interact with the server using
// JSON-RPC 2.0. The client is capable of accepting an arbitrary number of requests
// and having the server process the all at the same time. It's compatible with both
// btcd and bitcoind
func NewBatch(config *ConnConfig) (*Client, error) {
	if !config.HTTPPostMode {
		return nil, errors.New("http post mode is required to use batch client")
	}

	// The notification parameter is nil since notifications are not
	// supported in POST mode.
	client, err := New(config, nil)
	if err != nil {
		return nil, err
	}

	// New() already started the HTTP handlers, so only toggle batch
	// semantics.
	client.batch = true

	return client, nil
}

// Connect establishes the initial websocket connection.  This is necessary when
// a client was created after setting the DisableConnectOnNew field of the
// Config struct.
//
// Up to tries number of connections (each after an increasing backoff) will
// be tried if the connection can not be established.  The special value of 0
// indicates an unlimited number of connection attempts.
//
// This method will error if the client is not configured for websockets, if the
// connection has already been established, or if none of the connection
// attempts were successful.  It returns ErrClientShutdown if the client is shut
// down before the connection is established.
func (c *Client) Connect(tries int) error {
	c.mtx.Lock()
	defer c.mtx.Unlock()

	if c.config.HTTPPostMode {
		return ErrNotWebsocketClient
	}
	if c.wsConn != nil {
		return ErrClientAlreadyConnected
	}

	// Begin connection attempts.  Increase the backoff after each failed
	// attempt, up to a maximum of one minute.
	ctx, cancel := c.shutdownContext()
	defer cancel()
	var err error
	var backoff time.Duration
	for i := 0; tries == 0 || i < tries; i++ {
		select {
		case <-c.shutdown:
			return ErrClientShutdown
		default:
		}

		var wsConn *websocket.Conn
		wsConn, err = dial(ctx, c.config)
		if err != nil {
			backoff = connectionRetryInterval * time.Duration(i+1)
			if backoff > time.Minute {
				backoff = time.Minute
			}
			select {
			case <-time.After(backoff):
			case <-c.shutdown:
				return ErrClientShutdown
			}
			continue
		}

		// Connection was established.  Set the websocket connection
		// member of the client and start the goroutines necessary
		// to run the client.
		log.Infof("Established connection to RPC server %s",
			c.config.Host)
		c.wsConn = wsConn
		close(c.connEstablished)
		c.start(true)
		if !c.config.DisableAutoReconnect {
			c.wg.Add(1)
			go c.wsReconnectHandler()
		}
		return nil
	}

	// All connection attempts failed, so return the last error.
	return err
}

// BackendVersion retrieves the version of the backend the client is currently
// connected to.
func (c *Client) BackendVersion() (BackendVersion, error) {
	c.backendVersionMu.Lock()
	defer c.backendVersionMu.Unlock()

	if c.backendVersion != nil {
		return c.backendVersion, nil
	}

	// We'll start by calling GetInfo. This method doesn't exist for
	// bitcoind nodes as of v0.16.0, so we'll assume the client is connected
	// to a btcd backend if it does exist.
	info, err := c.GetInfo()

	switch err := err.(type) {
	// Parse the btcd version and cache it.
	case nil:
		log.Debugf("Detected btcd version: %v", info.Version)
		version := parseBtcdVersion(info.Version)
		c.backendVersion = version
		return c.backendVersion, nil

	// Inspect the RPC error to ensure the method was not found, otherwise
	// we actually ran into an error.
	case *btcjson.RPCError:
		if err.Code != btcjson.ErrRPCMethodNotFound.Code {
			return nil, fmt.Errorf("unable to detect btcd version: "+
				"%v", err)
		}

	default:
		return nil, fmt.Errorf("unable to detect btcd version: %v", err)
	}

	// Since the GetInfo method was not found, we assume the client is
	// connected to a bitcoind backend, which exposes its version through
	// GetNetworkInfo.
	networkInfo, err := c.GetNetworkInfo()
	if err != nil {
		return nil, fmt.Errorf("unable to detect bitcoind version: %v",
			err)
	}

	// Parse the bitcoind version and cache it.
	log.Debugf("Detected bitcoind version: %v", networkInfo.SubVersion)
	version := parseBitcoindVersion(networkInfo.SubVersion)
	c.backendVersion = &version

	return c.backendVersion, nil
}

func (c *Client) sendAsync() (FutureGetBulkResult, error) {
	c.batchLock.Lock()
	defer c.batchLock.Unlock()

	// If batchList is empty, there's nothing to send.
	if c.batchList.Len() == 0 {
		return nil, ErrEmptyBatch
	}

	// convert the array of marshalled json requests to a single request we can send
	responseChan := make(chan *Response, 1)
	marshalledRequest := []byte("[")
	for iter := c.batchList.Front(); iter != nil; iter = iter.Next() {
		request := iter.Value.(*jsonRequest)
		marshalledRequest = append(marshalledRequest, request.marshalledJSON...)
		marshalledRequest = append(marshalledRequest, []byte(",")...)
	}
	if len(marshalledRequest) > 0 {
		// removes the trailing comma to process the request individually
		marshalledRequest = marshalledRequest[:len(marshalledRequest)-1]
	}
	marshalledRequest = append(marshalledRequest, []byte("]")...)
	request := jsonRequest{
		id:             c.NextID(),
		method:         "",
		cmd:            nil,
		marshalledJSON: marshalledRequest,
		responseChan:   responseChan,
	}
	c.sendPostRequest(&request)
	return responseChan, nil
}

// failBatchRequests resolves every queued batch request with the provided error
// and clears all internal request tracking.
//
// This function is safe for concurrent access.
func (c *Client) failBatchRequests(err error) {
	c.requestLock.Lock()
	defer c.requestLock.Unlock()

	c.batchLock.Lock()
	defer c.batchLock.Unlock()

	for e := c.batchList.Front(); e != nil; e = e.Next() {
		req := e.Value.(*jsonRequest)

		// Resolve all pending futures on the first batch-level failure
		// so callers waiting on Receive don't block indefinitely.
		// Safe: batch-mode responseChan buffers are unwritten here,
		// so this send won't block while locks are held. Batch-mode
		// requests only use addRequest (not sendPostRequest), so each
		// responseChan buffer is still empty.
		req.responseChan <- &Response{err: err}
	}

	c.requestMap = make(map[uint64]*list.Element)
	c.batchList = list.New()

	// Batch-mode requests are tracked in batchList, so requestList should
	// already be empty. Keep this defensive reset for invariants and future
	// call paths.
	c.requestList.Init()
}

// Marshall's bulk requests and sends to the server
// creates a response channel to receive the response
func (c *Client) Send() error {
	future, err := c.sendAsync()
	if err != nil {
		return err
	}

	batchResp, err := future.Receive()
	if err != nil {
		c.failBatchRequests(err)
		return err
	}

	// Iterate each response and send it to the corresponding request.
	for id, resp := range batchResp {
		// Perform a GC on batchList and requestMap before moving
		// forward.
		request := c.removeRequest(id)
		if request == nil {
			// Perhaps another goroutine has already processed this request.
			continue
		}

		// If there's an error, we log it and continue to the next
		// request.
		fullResult, err := json.Marshal(resp.Result)
		if err != nil {
			log.Errorf("Unable to marshal result: %v for req=%v",
				err, request.id)

			continue
		}

		// If there's a response error, we send it back the request.
		var requestError error
		if resp.Error != nil {
			requestError = resp.Error
		}

		result := Response{
			result: fullResult,
			err:    requestError,
		}
		request.responseChan <- &result
	}

	return nil
}

// cutPrefix returns s without the provided leading prefix string
// and reports whether it found the prefix.
// If s doesn't start with prefix, cutPrefix returns s, false.
// If prefix is the empty string, cutPrefix returns s, true.
// Copied from go1.20 version.
func cutPrefix(s, prefix string) (after string, found bool) {
	if !strings.HasPrefix(s, prefix) {
		return s, false
	}
	return s[len(prefix):], true
}

// ParseAddressString converts an address in string format to a net.Addr that is
// compatible with btcd. UDP is not supported because btcd needs reliable
// connections.
func ParseAddressString(strAddress string) (net.Addr, error) {
	// Addresses can either be in unix://address, unixpacket://address URL
	// format, or just address:port host format for tcp.
	if after, ok := cutPrefix(strAddress, "unix://"); ok {
		return net.ResolveUnixAddr("unix", after)
	}
	if after, ok := cutPrefix(strAddress, "unixpacket://"); ok {
		return net.ResolveUnixAddr("unixpacket", after)
	}

	if strings.Contains(strAddress, "://") {
		// Not supporting :// anywhere in the host or path.
		return nil, fmt.Errorf("unsupported protocol in address: %s",
			strAddress)
	}

	// Parse it as a dummy URL to get the host and port.
	u, err := url.Parse("dummy://" + strAddress)
	if err != nil {
		return nil, err
	}
	return net.ResolveTCPAddr("tcp", verifyPort(u.Host))
}

// verifyPort makes sure that an address string has both a host and a port.
// If the address is just a port, then we'll assume that the user is using the
// shortcut to specify a localhost:port address.
func verifyPort(address string) string {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		// If the address itself is just an integer, then we'll assume
		// that we're mapping this directly to a localhost:port pair.
		// This ensures we maintain the legacy behavior.
		if _, err := strconv.Atoi(address); err == nil {
			return net.JoinHostPort("localhost", address)
		}

		// Otherwise, we'll assume that the address just failed to
		// attach its own port, so we'll leave it as is. In the
		// case of IPv6 addresses, if the host is already surrounded by
		// brackets, then we'll avoid using the JoinHostPort function,
		// since it will always add a pair of brackets.
		if strings.HasPrefix(address, "[") {
			return address
		}
		return net.JoinHostPort(address, "")
	}

	// In the case that both the host and port are empty, we'll use an empty
	// port.
	if host == "" && port == "" {
		return ":"
	}

	return address
}
