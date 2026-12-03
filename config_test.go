package main

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/stretchr/testify/require"
)

func TestValidateMaxPeers(t *testing.T) {
	tests := []struct {
		name     string
		maxPeers int
		wantErr  bool
	}{
		{name: "negative", maxPeers: -1, wantErr: true},
		{name: "zero", wantErr: true},
		{name: "positive", maxPeers: 1},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateMaxPeers(test.maxPeers)
			if test.wantErr && err == nil {
				t.Fatal("expected validation error")
			}
			if !test.wantErr && err != nil {
				t.Fatalf("unexpected validation error: %v", err)
			}
		})
	}
}

// TestProxyTorIsolation checks when --torisolation applies to --proxy: always,
// unless --onion is set too, in which case it applies to the onion proxy.
func TestProxyTorIsolation(t *testing.T) {
	tests := []struct {
		name         string
		torIsolation bool
		onionProxy   string
		want         bool
	}{
		{name: "isolation", torIsolation: true, want: true},
		{name: "no isolation"},
		{
			name:         "bridge mode",
			torIsolation: true,
			onionProxy:   "127.0.0.1:9050",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := proxyTorIsolation(
				test.torIsolation, test.onionProxy,
			)
			if got != test.want {
				t.Fatalf("got %v, want %v", got, test.want)
			}
		})
	}
}

var (
	rpcuserRegexp = regexp.MustCompile("(?m)^rpcuser=.+$")
	rpcpassRegexp = regexp.MustCompile("(?m)^rpcpass=.+$")
)

func TestCreateDefaultConfigFile(t *testing.T) {
	// find out where the sample config lives
	_, path, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatalf("Failed finding config file path")
	}
	sampleConfigFile := filepath.Join(filepath.Dir(path), "sample-btcd.conf")

	// Setup a temporary directory
	tmpDir := t.TempDir()
	testpath := filepath.Join(tmpDir, "test.conf")

	// copy config file to location of btcd binary
	data, err := os.ReadFile(sampleConfigFile)
	if err != nil {
		t.Fatalf("Failed reading sample config file: %v", err)
	}
	appPath, err := filepath.Abs(filepath.Dir(os.Args[0]))
	if err != nil {
		t.Fatalf("Failed obtaining app path: %v", err)
	}
	tmpConfigFile := filepath.Join(appPath, "sample-btcd.conf")
	err = os.WriteFile(tmpConfigFile, data, 0644)
	if err != nil {
		t.Fatalf("Failed copying sample config file: %v", err)
	}

	err = createDefaultConfigFile(testpath)

	if err != nil {
		t.Fatalf("Failed to create a default config file: %v", err)
	}

	content, err := os.ReadFile(testpath)
	if err != nil {
		t.Fatalf("Failed to read generated default config file: %v", err)
	}

	if !rpcuserRegexp.Match(content) {
		t.Error("Could not find rpcuser in generated default config file.")
	}

	if !rpcpassRegexp.Match(content) {
		t.Error("Could not find rpcpass in generated default config file.")
	}
}

// TestTestNet5Params makes sure the parameters btcd uses for the test network
// (version 5) don't collide with the ones of the other test networks.
func TestTestNet5Params(t *testing.T) {
	require.Equal(t, &chaincfg.TestNet5Params, testNet5Params.Params)

	// The peer-to-peer port is defined by BIP0095. As for the other
	// networks, the RPC port is the peer-to-peer port plus one.
	require.Equal(t, "18353", testNet5Params.DefaultPort)
	require.Equal(t, "18354", testNet5Params.rpcPort)

	// Each network needs its own sub directory for the data and the logs
	// as well as its own peer-to-peer port.
	otherNets := []*params{
		&mainNetParams, &regressionNetParams, &testNet3Params,
		&testNet4Params, &simNetParams, &sigNetParams,
	}
	require.Equal(t, "testnet5", netName(&testNet5Params))
	for _, otherNet := range otherNets {
		require.NotEqual(
			t, netName(otherNet), netName(&testNet5Params),
		)
		require.NotEqual(
			t, otherNet.DefaultPort, testNet5Params.DefaultPort,
		)
		require.NotEqual(t, otherNet.rpcPort, testNet5Params.rpcPort)
		require.NotEqual(t, otherNet.Net, testNet5Params.Net)
	}
}
