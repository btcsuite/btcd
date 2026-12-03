package main

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/wire/v2"
)

// TestNotificationRegistrationReturnsAfterShutdown checks that websocket
// registration calls release a paused caller after the manager stops.
func TestNotificationRegistrationReturnsAfterShutdown(t *testing.T) {
	client := &wsClient{}
	outpoint := &wire.OutPoint{}
	tests := []struct {
		name string
		call func(*wsNotificationManager)
	}{
		{"add client", func(m *wsNotificationManager) { m.AddClient(client) }},
		{"register blocks", func(m *wsNotificationManager) { m.RegisterBlockUpdates(client) }},
		{"unregister blocks", func(m *wsNotificationManager) { m.UnregisterBlockUpdates(client) }},
		{"register mempool", func(m *wsNotificationManager) { m.RegisterNewMempoolTxsUpdates(client) }},
		{"unregister mempool", func(m *wsNotificationManager) { m.UnregisterNewMempoolTxsUpdates(client) }},
		{"register spent", func(m *wsNotificationManager) { m.RegisterSpentRequests(client, []*wire.OutPoint{outpoint}) }},
		{"unregister spent", func(m *wsNotificationManager) { m.UnregisterSpentRequest(client, outpoint) }},
		{"register address", func(m *wsNotificationManager) { m.RegisterTxOutAddressRequests(client, []string{"addr"}) }},
		{"unregister address", func(m *wsNotificationManager) { m.UnregisterTxOutAddressRequest(client, "addr") }},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			manager := newWsNotificationManager(&rpcServer{})
			manager.Start()
			manager.Shutdown()
			manager.WaitForShutdown()

			done := make(chan struct{})
			go func() {
				test.call(manager)
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(time.Second):
				// Release a blocked sender before reporting the old behavior.
				<-manager.queueNotification
				<-done
				t.Fatal("registration blocked after notification manager shutdown")
			}
		})
	}
}
