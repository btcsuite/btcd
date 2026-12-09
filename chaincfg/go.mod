module github.com/btcsuite/btcd/chaincfg/v2

go 1.26.10

require (
	github.com/btcsuite/btcd/chainhash/v2 v2.0.0
	github.com/btcsuite/btcd/wire/v2 v2.0.0
	github.com/davecgh/go-spew v1.1.1
	github.com/stretchr/testify v1.12.1
)

require (
	go.yaml.in/yaml/v3 v3.0.5 // indirect
	golang.org/x/crypto v0.57.0 // indirect
	golang.org/x/sys v0.48.0 // indirect
)

// The testnet5 parameters (BIP 95) make use of the network magic that is added
// to the wire module at the same time.
//
// TODO: Remove the replace directive once the wire module is tagged.
replace github.com/btcsuite/btcd/wire/v2 => ../wire
