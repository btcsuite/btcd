package psbt

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const versionTestPacketPrefix = "cHNidP8BAD0CAAAAAQAAAAAAAAAAAAAA" +
	"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" +
	"AAAAAAAAAegDAAAAAAAAAVEAAAAA"

// TestVersionValidation ensures global PSBT versions are validated while an
// explicit version 0 continues to round-trip unchanged.
func TestVersionValidation(t *testing.T) {
	tests := []struct {
		name      string
		suffix    string
		wantError bool
	}{
		{
			name:   "explicit version zero",
			suffix: "AfsEAAAAAAAAAA==",
		},
		{
			name:      "unsupported version one",
			suffix:    "AfsEAQAAAAAAAA==",
			wantError: true,
		},
		{
			name:      "unsupported version two",
			suffix:    "AfsEAgAAAAAAAA==",
			wantError: true,
		},
		{
			name:      "unsupported large version",
			suffix:    "AfsEXnt3CQAAAA==",
			wantError: true,
		},
		{
			name:      "three byte version",
			suffix:    "AfsDAAAAAAAA",
			wantError: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			encoded := versionTestPacketPrefix + test.suffix

			packet, err := NewFromRawBytes(
				strings.NewReader(encoded), true,
			)
			if test.wantError {
				require.Error(t, err)
				require.Nil(t, packet)

				return
			}

			require.NoError(t, err)

			var buf bytes.Buffer
			require.NoError(t, packet.Serialize(&buf))
			require.Equal(
				t, encoded,
				base64.StdEncoding.EncodeToString(buf.Bytes()),
			)
		})
	}
}
