// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package btcjson_test

import (
	"encoding/json"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
)

// TestNullRequestUnmarshal checks that a null RPC frame cannot panic.
func TestNullRequestUnmarshal(t *testing.T) {
	var request btcjson.Request
	if err := json.Unmarshal([]byte("null"), &request); err != nil {
		t.Fatal(err)
	}
	if request.Method != "" {
		t.Fatalf("unexpected method after null request: %q", request.Method)
	}
}

// TestInvalidScriptPubKeyAddress checks malformed registered RPC parameters.
func TestInvalidScriptPubKeyAddress(t *testing.T) {
	for _, address := range []string{"{}", `{"address":null}`, `{"address":4}`} {
		t.Run(address, func(t *testing.T) {
			request := &btcjson.Request{
				Method: "importmulti",
				Params: []json.RawMessage{json.RawMessage(
					`[{"scriptPubKey":` + address + `}]`,
				)},
			}
			if _, err := btcjson.UnmarshalCmd(request); err == nil {
				t.Fatal("expected invalid scriptPubKey address error")
			}
		})
	}
}

// TestNullTemplateRequestUnmarshal checks direct decoding of a null request.
func TestNullTemplateRequestUnmarshal(t *testing.T) {
	var request btcjson.TemplateRequest
	if err := request.UnmarshalJSON([]byte("null")); err != nil {
		t.Fatal(err)
	}
}
