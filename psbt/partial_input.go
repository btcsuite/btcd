package psbt

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"sort"

	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// PInput is a struct encapsulating all the data that can be attached to any
// specific input of the PSBT.
type PInput struct {
	NonWitnessUtxo         *wire.MsgTx
	WitnessUtxo            *wire.TxOut
	PartialSigs            []*PartialSig
	SighashType            txscript.SigHashType
	RedeemScript           []byte
	WitnessScript          []byte
	Bip32Derivation        []*Bip32Derivation
	FinalScriptSig         []byte
	FinalScriptWitness     []byte
	TaprootKeySpendSig     []byte
	TaprootScriptSpendSig  []*TaprootScriptSpendSig
	TaprootLeafScript      []*TaprootTapLeafScript
	TaprootBip32Derivation []*TaprootBip32Derivation
	TaprootInternalKey     []byte
	TaprootMerkleRoot      []byte
	Unknowns               []*Unknown
	PreviousTxid           []byte
	OutputIndex            uint32
	TimeLocktime           uint32
	HeightLocktime         uint32
	Sequence               uint32
}

// NewPsbtInput creates an instance of PsbtInput given either a nonWitnessUtxo
// or a witnessUtxo.
//
// NOTE: Only one of the two arguments should be specified, with the other
// being `nil`; otherwise the created PsbtInput object will fail IsSane()
// checks and will not be usable.
func NewPsbtInput(nonWitnessUtxo *wire.MsgTx, witnessUtxo *wire.TxOut) *PInput {
	return &PInput{
		NonWitnessUtxo:     nonWitnessUtxo,
		WitnessUtxo:        witnessUtxo,
		PartialSigs:        []*PartialSig{},
		SighashType:        0,
		RedeemScript:       nil,
		WitnessScript:      nil,
		Bip32Derivation:    []*Bip32Derivation{},
		FinalScriptSig:     nil,
		FinalScriptWitness: nil,
		Unknowns:           nil,
	}
}

// IsSane returns true only if there are no conflicting values in the Psbt
// PInput. For segwit v0 no checks are currently implemented.
func (pi *PInput) IsSane() bool {
	// TODO(guggero): Implement sanity checks for segwit v1. For segwit v0
	// it is unsafe to only rely on the witness UTXO so we don't check that
	// only one is set anymore.
	// See https://github.com/bitcoin/bitcoin/pull/19215.

	return true
}

func (pi *PInput) addUnknown(keyCode uint64, keyData, value []byte) error {
	key := make([]byte, 0, 9+len(keyData))
	key = append(key, keyTypeBytes(keyCode)...)
	key = append(key, keyData...)
	newUnknown := &Unknown{
		Key:   key,
		Value: value,
	}

	// Duplicate key+keyData combinations are not allowed (per PSBT spec)
	for _, x := range pi.Unknowns {
		if bytes.Equal(x.Key, newUnknown.Key) {

			return ErrDuplicateKey
		}
	}

	pi.Unknowns = append(pi.Unknowns, newUnknown)
	return nil
}

// CopyInputFields copies all relevant input fields and unknowns from another
// PInput. This preserves PSBTv2 transaction fields and unknown fields that must
// be retained during finalization as mandated by BIP-370.
//
// For PSBTv0: Only unknowns are relevant (other fields are zero)
// For PSBTv2: All fields contain important data that must be preserved
//
// It performs a deep copy of the Unknowns slice to ensure the new PInput
// is memory-independent from the source.
//
// BIP-370 Requirement:
//
//	"The PSBT_IN_PREVIOUS_TXID, PSBT_IN_OUTPUT_INDEX, PSBT_IN_SEQUENCE,
//	 PSBT_IN_REQUIRED_TIME_LOCKTIME, and PSBT_IN_REQUIRED_HEIGHT_LOCKTIME
//	 fields must be retained."
func (pi *PInput) CopyInputFields(from *PInput) {
	pi.PreviousTxid = from.PreviousTxid
	pi.OutputIndex = from.OutputIndex
	pi.Sequence = from.Sequence
	pi.TimeLocktime = from.TimeLocktime
	pi.HeightLocktime = from.HeightLocktime

	// Deep copy Unknowns (applies to both v0 and v2)
	if len(from.Unknowns) > 0 {
		pi.Unknowns = make([]*Unknown, len(from.Unknowns))
		for i, u := range from.Unknowns {
			pi.Unknowns[i] = &Unknown{
				Key:   bytes.Clone(u.Key),
				Value: bytes.Clone(u.Value),
			}
		}
	}
}

// deserialize attempts to deserialize a new PInput from the passed io.Reader.
func (pi *PInput) deserialize(r io.Reader, version uint32) error {
	var (
		outputIndexSeen  bool
		sequenceSeen     bool
		timeLocktimeSeen bool
		heightLockSeen   bool
	)

	for {
		keyCode, keyData, err := getKey(r)
		if err != nil {
			return err
		}
		if keyCode == -1 {
			// Reached separator byte, this section is done.
			break
		}
		value, err := wire.ReadVarBytes(
			r, 0, MaxPsbtValueLength, "PSBT value",
		)
		if err != nil {
			return err
		}

		// BIP-370: If the PSBT version is 0, PSBTv2-only fields
		// (like sequence, txid, output index, and locktimes)
		// must not be present. If they are, the PSBT is invalid.
		switch version {
		case PsbtVersion0:
			switch InputType(keyCode) {
			case PreviousTxidInputType, SpentOutputIndexInputType,
				SequenceInputType, TimeLocktimeInputType,
				HeightLocktimeInputType:
				return ErrInvalidPsbtFormat
			}
		}
		switch InputType(keyCode) {

		case NonWitnessUtxoType:
			if pi.NonWitnessUtxo != nil {
				return ErrDuplicateKey
			}
			if keyData != nil {
				return ErrInvalidKeyData
			}
			tx, err := readTransaction(value, false)
			if err != nil {
				return err
			}
			pi.NonWitnessUtxo = tx

		case WitnessUtxoType:
			if pi.WitnessUtxo != nil {
				return ErrDuplicateKey
			}
			if keyData != nil {
				return ErrInvalidKeyData
			}
			txout, err := readTxOut(value)
			if err != nil {
				return err
			}
			pi.WitnessUtxo = txout

		case PartialSigType:
			newPartialSig := PartialSig{
				PubKey:    keyData,
				Signature: value,
			}

			if !newPartialSig.checkValid() {
				return ErrInvalidPsbtFormat
			}

			// Duplicate keys are not allowed.
			for _, x := range pi.PartialSigs {
				if bytes.Equal(x.PubKey, newPartialSig.PubKey) {
					return ErrDuplicateKey
				}
			}

			pi.PartialSigs = append(pi.PartialSigs, &newPartialSig)

		case SighashType:
			if pi.SighashType != 0 {
				return ErrDuplicateKey
			}
			if keyData != nil {
				return ErrInvalidKeyData
			}

			// Bounds check on value here since the sighash type
			// must be a 32-bit unsigned integer.
			if len(value) != 4 {
				return ErrInvalidKeyData
			}

			sighashType := txscript.SigHashType(
				binary.LittleEndian.Uint32(value),
			)
			pi.SighashType = sighashType

		case RedeemScriptInputType:
			if pi.RedeemScript != nil {
				return ErrDuplicateKey
			}
			if keyData != nil {
				return ErrInvalidKeyData
			}
			pi.RedeemScript = value

		case WitnessScriptInputType:
			if pi.WitnessScript != nil {
				return ErrDuplicateKey
			}
			if keyData != nil {
				return ErrInvalidKeyData
			}
			pi.WitnessScript = value

		case Bip32DerivationInputType:
			if !validatePubkey(keyData) {
				return ErrInvalidPsbtFormat
			}
			master, derivationPath, err := ReadBip32Derivation(
				value,
			)
			if err != nil {
				return err
			}

			// Duplicate keys are not allowed
			for _, x := range pi.Bip32Derivation {
				if bytes.Equal(x.PubKey, keyData) {
					return ErrDuplicateKey
				}
			}

			pi.Bip32Derivation = append(
				pi.Bip32Derivation, &Bip32Derivation{
					PubKey:               keyData,
					MasterKeyFingerprint: master,
					Bip32Path:            derivationPath,
				},
			)

		case FinalScriptSigType:
			if pi.FinalScriptSig != nil {
				return ErrDuplicateKey
			}
			if keyData != nil {
				return ErrInvalidKeyData
			}

			pi.FinalScriptSig = value

		case FinalScriptWitnessType:
			if pi.FinalScriptWitness != nil {
				return ErrDuplicateKey
			}
			if keyData != nil {
				return ErrInvalidKeyData
			}

			pi.FinalScriptWitness = value

		case TaprootKeySpendSignatureType:
			if pi.TaprootKeySpendSig != nil {
				return ErrDuplicateKey
			}
			if keyData != nil {
				return ErrInvalidKeyData
			}

			// The signature can either be 64 or 65 bytes.
			switch {
			case len(value) == schnorrSigMinLength:
				if !validateSchnorrSignature(value) {
					return ErrInvalidKeyData
				}

			case len(value) == schnorrSigMaxLength:
				if !validateSchnorrSignature(
					value[0:schnorrSigMinLength],
				) {

					return ErrInvalidKeyData
				}

			default:
				return ErrInvalidKeyData
			}

			pi.TaprootKeySpendSig = value

		case TaprootScriptSpendSignatureType:
			// The key data for the script spend signature is:
			//   <xonlypubkey> <leafhash>
			if len(keyData) != 32*2 {
				return ErrInvalidKeyData
			}

			newPartialSig := TaprootScriptSpendSig{
				XOnlyPubKey: keyData[:32],
				LeafHash:    keyData[32:],
			}

			// The signature can either be 64 or 65 bytes.
			switch {
			case len(value) == schnorrSigMinLength:
				newPartialSig.Signature = value
				newPartialSig.SigHash = txscript.SigHashDefault

			case len(value) == schnorrSigMaxLength:
				newPartialSig.Signature = value[0:schnorrSigMinLength]
				newPartialSig.SigHash = txscript.SigHashType(
					value[schnorrSigMinLength],
				)

			default:
				return ErrInvalidKeyData
			}

			if !newPartialSig.checkValid() {
				return ErrInvalidKeyData
			}

			// Duplicate keys are not allowed.
			for _, x := range pi.TaprootScriptSpendSig {
				if x.EqualKey(&newPartialSig) {
					return ErrDuplicateKey
				}
			}

			pi.TaprootScriptSpendSig = append(
				pi.TaprootScriptSpendSig, &newPartialSig,
			)

		case TaprootLeafScriptType:
			if len(value) < 1 {
				return ErrInvalidKeyData
			}

			newLeafScript := TaprootTapLeafScript{
				ControlBlock: keyData,
				Script:       value[:len(value)-1],
				LeafVersion: txscript.TapscriptLeafVersion(
					value[len(value)-1],
				),
			}

			if !newLeafScript.checkValid() {
				return ErrInvalidKeyData
			}

			// Duplicate keys are not allowed.
			for _, x := range pi.TaprootLeafScript {
				if bytes.Equal(
					x.ControlBlock,
					newLeafScript.ControlBlock,
				) {

					return ErrDuplicateKey
				}
			}

			pi.TaprootLeafScript = append(
				pi.TaprootLeafScript, &newLeafScript,
			)

		case TaprootBip32DerivationInputType:
			if !validateXOnlyPubkey(keyData) {
				return ErrInvalidKeyData
			}

			taprootDerivation, err := ReadTaprootBip32Derivation(
				keyData, value,
			)
			if err != nil {
				return err
			}

			// Duplicate keys are not allowed.
			for _, x := range pi.TaprootBip32Derivation {
				if bytes.Equal(x.XOnlyPubKey, keyData) {
					return ErrDuplicateKey
				}
			}

			pi.TaprootBip32Derivation = append(
				pi.TaprootBip32Derivation, taprootDerivation,
			)

		case TaprootInternalKeyInputType:
			if pi.TaprootInternalKey != nil {
				return ErrDuplicateKey
			}
			if keyData != nil {
				return ErrInvalidKeyData
			}

			if !validateXOnlyPubkey(value) {
				return ErrInvalidKeyData
			}

			pi.TaprootInternalKey = value

		case TaprootMerkleRootType:
			if pi.TaprootMerkleRoot != nil {
				return ErrDuplicateKey
			}
			if keyData != nil {
				return ErrInvalidKeyData
			}

			pi.TaprootMerkleRoot = value

		case PreviousTxidInputType:
			if pi.PreviousTxid != nil {
				return ErrDuplicateKey
			}
			if keyData != nil {
				if err := pi.addUnknown(
					uint64(keyCode), keyData, value,
				); err != nil {

					return err
				}
				break
			}
			if len(value) != 32 {
				return ErrInvalidKeyData
			}

			if bytes.Equal(value, make([]byte, 32)) {
				return ErrInvalidKeyData
			}

			pi.PreviousTxid = value

		case SpentOutputIndexInputType:
			if keyData != nil {
				if err := pi.addUnknown(
					uint64(keyCode), keyData, value,
				); err != nil {

					return err
				}
				break
			}
			if outputIndexSeen {
				return ErrDuplicateKey
			}
			if len(value) != 4 {
				return ErrInvalidKeyData
			}
			pi.OutputIndex = binary.LittleEndian.Uint32(value)
			outputIndexSeen = true

		case TimeLocktimeInputType:
			if keyData != nil {
				if err := pi.addUnknown(
					uint64(keyCode), keyData, value,
				); err != nil {

					return err
				}
				break
			}
			if timeLocktimeSeen {
				return ErrDuplicateKey
			}
			if len(value) != 4 {
				return ErrInvalidKeyData
			}
			timeLock := binary.LittleEndian.Uint32(value)
			if timeLock < 500000000 {
				return ErrInvalidKeyData
			}
			pi.TimeLocktime = timeLock
			timeLocktimeSeen = true

		case HeightLocktimeInputType:
			if keyData != nil {
				if err := pi.addUnknown(
					uint64(keyCode), keyData, value,
				); err != nil {

					return err
				}
				break
			}
			if heightLockSeen {
				return ErrDuplicateKey
			}
			if len(value) != 4 {
				return ErrInvalidKeyData
			}
			heightLock := binary.LittleEndian.Uint32(value)
			if heightLock == 0 || heightLock >= 500000000 {
				return ErrInvalidKeyData
			}
			pi.HeightLocktime = heightLock
			heightLockSeen = true

		case SequenceInputType:
			if keyData != nil {
				if err := pi.addUnknown(
					uint64(keyCode), keyData, value,
				); err != nil {

					return err
				}
				break
			}
			if sequenceSeen {
				return ErrDuplicateKey
			}
			if len(value) != 4 {
				return ErrInvalidKeyData
			}
			pi.Sequence = binary.LittleEndian.Uint32(value)
			sequenceSeen = true

		default:
			if err := pi.addUnknown(
				uint64(keyCode), keyData, value,
			); err != nil {

				return err
			}
		}

	}

	switch version {
	case PsbtVersion2:
		if pi.PreviousTxid == nil || !outputIndexSeen {
			return ErrInvalidPsbtFormat
		}
	}

	return nil
}

// serialize attempts to serialize the target PInput into the passed io.Writer.
func (pi *PInput) serialize(w io.Writer, version uint32) error {
	if !pi.IsSane() {
		return ErrInvalidPsbtFormat
	}

	if pi.NonWitnessUtxo != nil {
		var buf bytes.Buffer
		err := pi.NonWitnessUtxo.Serialize(&buf)
		if err != nil {
			return err
		}

		err = serializeKVPairWithType(
			w, uint8(NonWitnessUtxoType), nil, buf.Bytes(),
		)
		if err != nil {
			return err
		}
	}
	if pi.WitnessUtxo != nil {
		var buf bytes.Buffer
		err := wire.WriteTxOut(&buf, 0, 0, pi.WitnessUtxo)
		if err != nil {
			return err
		}

		err = serializeKVPairWithType(
			w, uint8(WitnessUtxoType), nil, buf.Bytes(),
		)
		if err != nil {
			return err
		}
	}
	if pi.FinalScriptSig == nil && pi.FinalScriptWitness == nil {
		sort.Sort(PartialSigSorter(pi.PartialSigs))
		for _, ps := range pi.PartialSigs {
			err := serializeKVPairWithType(
				w, uint8(PartialSigType), ps.PubKey,
				ps.Signature,
			)
			if err != nil {
				return err
			}
		}

		if pi.SighashType != 0 {
			var shtBytes [4]byte
			binary.LittleEndian.PutUint32(
				shtBytes[:], uint32(pi.SighashType),
			)

			err := serializeKVPairWithType(
				w, uint8(SighashType), nil, shtBytes[:],
			)
			if err != nil {
				return err
			}
		}

		if pi.RedeemScript != nil {
			err := serializeKVPairWithType(
				w, uint8(RedeemScriptInputType), nil,
				pi.RedeemScript,
			)
			if err != nil {
				return err
			}
		}

		if pi.WitnessScript != nil {
			err := serializeKVPairWithType(
				w, uint8(WitnessScriptInputType), nil,
				pi.WitnessScript,
			)
			if err != nil {
				return err
			}
		}

		sort.Sort(Bip32Sorter(pi.Bip32Derivation))
		for _, kd := range pi.Bip32Derivation {
			err := serializeKVPairWithType(
				w, uint8(Bip32DerivationInputType), kd.PubKey,
				SerializeBIP32Derivation(
					kd.MasterKeyFingerprint, kd.Bip32Path,
				),
			)
			if err != nil {
				return err
			}
		}
	}

	if pi.FinalScriptSig != nil {
		err := serializeKVPairWithType(
			w, uint8(FinalScriptSigType), nil, pi.FinalScriptSig,
		)
		if err != nil {
			return err
		}
	}

	if pi.FinalScriptWitness != nil {
		err := serializeKVPairWithType(
			w, uint8(FinalScriptWitnessType), nil,
			pi.FinalScriptWitness,
		)
		if err != nil {
			return err
		}
	}

	// PSBTv2 fields (0x0e-0x12) are serialized here, between
	// FinalScriptWitness (0x08) and Taproot fields (0x13+), to maintain
	// the ascending key order required by BIP-174.
	switch version {
	case PsbtVersion2:
		if pi.PreviousTxid != nil {
			err := serializeKVPairWithType(
				w, uint8(PreviousTxidInputType), nil,
				pi.PreviousTxid,
			)
			if err != nil {
				return err
			}
		}

		var outIndexByte [4]byte
		binary.LittleEndian.PutUint32(outIndexByte[:], pi.OutputIndex)
		err := serializeKVPairWithType(
			w, uint8(SpentOutputIndexInputType), nil,
			outIndexByte[:],
		)
		if err != nil {
			return err
		}

		if pi.Sequence != wire.MaxTxInSequenceNum {
			var seqBytes [4]byte
			binary.LittleEndian.PutUint32(seqBytes[:], pi.Sequence)
			err := serializeKVPairWithType(
				w, uint8(SequenceInputType), nil, seqBytes[:],
			)
			if err != nil {
				return err
			}
		}

		if pi.TimeLocktime != 0 {
			if pi.TimeLocktime < 500000000 {
				return ErrInvalidPsbtFormat
			}
			var timeLockBytes [4]byte
			binary.LittleEndian.PutUint32(
				timeLockBytes[:], pi.TimeLocktime,
			)
			err := serializeKVPairWithType(
				w, uint8(TimeLocktimeInputType), nil,
				timeLockBytes[:],
			)
			if err != nil {
				return err
			}
		}

		if pi.HeightLocktime != 0 {
			if pi.HeightLocktime >= 500000000 {
				return ErrInvalidPsbtFormat
			}
			var heightLockBytes [4]byte
			binary.LittleEndian.PutUint32(
				heightLockBytes[:], pi.HeightLocktime,
			)
			err := serializeKVPairWithType(
				w, uint8(HeightLocktimeInputType), nil,
				heightLockBytes[:],
			)
			if err != nil {
				return err
			}
		}
	}

	// Taproot fields (0x13-0x18) are only written for non-finalized inputs.
	if pi.FinalScriptSig == nil && pi.FinalScriptWitness == nil {
		if pi.TaprootKeySpendSig != nil {
			err := serializeKVPairWithType(
				w, uint8(TaprootKeySpendSignatureType), nil,
				pi.TaprootKeySpendSig,
			)
			if err != nil {
				return err
			}
		}

		for idx, scriptSpend := range pi.TaprootScriptSpendSig {
			if scriptSpend == nil {
				return fmt.Errorf("nil taproot script spend "+
					"signature at index %d: %w", idx,
					ErrInvalidPsbtFormat)
			}
		}
		sort.Slice(pi.TaprootScriptSpendSig, func(i, j int) bool {
			return pi.TaprootScriptSpendSig[i].SortBefore(
				pi.TaprootScriptSpendSig[j],
			)
		})
		for _, scriptSpend := range pi.TaprootScriptSpendSig {
			keyData := append([]byte{}, scriptSpend.XOnlyPubKey...)
			keyData = append(keyData, scriptSpend.LeafHash...)
			value := append([]byte{}, scriptSpend.Signature...)
			if scriptSpend.SigHash != txscript.SigHashDefault {
				value = append(value, byte(scriptSpend.SigHash))
			}
			err := serializeKVPairWithType(
				w, uint8(TaprootScriptSpendSignatureType),
				keyData, value,
			)
			if err != nil {
				return err
			}
		}

		for idx, leafScript := range pi.TaprootLeafScript {
			if leafScript == nil {
				return fmt.Errorf("nil taproot leaf script at "+
					"index %d: %w", idx, ErrInvalidPsbtFormat)
			}
		}
		sort.Slice(pi.TaprootLeafScript, func(i, j int) bool {
			return pi.TaprootLeafScript[i].SortBefore(
				pi.TaprootLeafScript[j],
			)
		})
		for _, leafScript := range pi.TaprootLeafScript {
			value := append([]byte{}, leafScript.Script...)
			value = append(value, byte(leafScript.LeafVersion))
			err := serializeKVPairWithType(
				w, uint8(TaprootLeafScriptType),
				leafScript.ControlBlock, value,
			)
			if err != nil {
				return err
			}
		}

		for idx, derivation := range pi.TaprootBip32Derivation {
			if derivation == nil {
				return fmt.Errorf("nil taproot BIP32 derivation at "+
					"index %d: %w", idx, ErrInvalidPsbtFormat)
			}
		}
		sort.Slice(pi.TaprootBip32Derivation, func(i, j int) bool {
			return pi.TaprootBip32Derivation[i].SortBefore(
				pi.TaprootBip32Derivation[j],
			)
		})
		for _, derivation := range pi.TaprootBip32Derivation {
			value, err := SerializeTaprootBip32Derivation(
				derivation,
			)
			if err != nil {
				return err
			}
			err = serializeKVPairWithType(
				w, uint8(TaprootBip32DerivationInputType),
				derivation.XOnlyPubKey, value,
			)
			if err != nil {
				return err
			}
		}

		if pi.TaprootInternalKey != nil {
			err := serializeKVPairWithType(
				w, uint8(TaprootInternalKeyInputType), nil,
				pi.TaprootInternalKey,
			)
			if err != nil {
				return err
			}
		}

		if pi.TaprootMerkleRoot != nil {
			err := serializeKVPairWithType(
				w, uint8(TaprootMerkleRootType), nil,
				pi.TaprootMerkleRoot,
			)
			if err != nil {
				return err
			}
		}
	}

	// Unknown is a special case; we don't have a key type, only a key and
	// a value field.
	for _, kv := range pi.Unknowns {
		err := serializeKVpair(w, kv.Key, kv.Value)
		if err != nil {
			return err
		}
	}

	return nil
}
