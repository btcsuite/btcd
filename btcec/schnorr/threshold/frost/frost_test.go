package frost

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcec/v2/schnorr/threshold"
	"github.com/btcsuite/btcd/btcec/v2/schnorr/threshold/internal"
	"github.com/btcsuite/btcd/btcec/v2/schnorr/threshold/simplpedpop"
	"github.com/stretchr/testify/require"
)

func TestSignAndVerifyRandom(ht *testing.T) {
	const iterations = 6

	for i := range iterations {
		n := internal.RandIntForTest(ht, 9) + 2
		t := internal.RandIntForTest(ht, n-1) + 2
		require.True(ht, t <= n)

		ht.Run(
			fmt.Sprintf("%d/%d of %d", i+1, t, n),
			func(ht *testing.T) {
				testSignAndVerify(ht, n, t)
			},
		)
	}
}

func testSignAndVerify(ht *testing.T, n, t int) {
	// Do a DKG
	var (
		seeds      = make([]*[32]byte, 0, n)
		pStates    = make([]*simplpedpop.ParticipantState, 0, n)
		pMsgs      = make([]*simplpedpop.ParticipantMessage, 0, n)
		pShares    = make([][]*btcec.ModNScalar, 0, n)
		dkgOutputs = make([]*threshold.DKGOutput, 0, n+1)
	)

	for i := range n {
		seed := internal.Rand32IntForTest(ht)
		pState, pMsg, pShare, err := simplpedpop.ParticipantStep1(
			seed, t, n, i, internal.Rand32IntForTest(ht),
		)
		require.NoError(ht, err)

		seeds = append(seeds, seed)
		pStates = append(pStates, pState)
		pShares = append(pShares, pShare)
		pMsgs = append(pMsgs, pMsg)
	}

	cMsg, cDkgOutput, _, err := simplpedpop.CoordinatorStep(pMsgs, t, n)
	require.NoError(ht, err)

	dkgOutputs = append(dkgOutputs, cDkgOutput)

	for i, pState := range pStates {
		partialShares := make([]*btcec.ModNScalar, 0, n)
		for _, share := range pShares {
			partialShares = append(partialShares, share[i])
		}

		secShare := simplpedpop.ParticipantStep2PrepareSecShare(
			partialShares,
		)

		dkgOutput, _, err := simplpedpop.ParticipantStep2(
			pState, cMsg, secShare,
		)
		require.NoError(ht, err)

		dkgOutputs = append(dkgOutputs, dkgOutput)
	}

	// This isn't actually used, but we check it to cover the
	// ValidateThresholdInfo function.
	threshPk := dkgOutputs[0].ThresholdPubKey
	thresholdInfo := &ThresholdInfo{
		T:               t,
		ThresholdPubKey: threshPk,
		PubShares:       dkgOutputs[0].PubShares,
	}
	require.NoError(ht, ValidateThresholdInfo(thresholdInfo))

	// Do a signing
	signerIds, signerShares := RandSignersForTest(
		ht, dkgOutputs[0].PubShares, t,
	)
	signerCount := len(signerIds)
	require.Equal(ht, signerCount, len(signerShares))
	require.True(ht, signerCount >= t)
	require.True(ht, signerCount <= n)

	require.NoError(ht, ValidateSessionParams(
		n, t, signerIds, signerShares, threshPk,
	))

	var (
		msg        = internal.Rand32IntForTest(ht)
		msgBytes   = msg[:]
		v          = internal.RandIntForTest(ht, 4)
		tweaks     = make([]*[32]byte, 0, v)
		tweakModes = make([]bool, 0, v)
	)

	for _ = range v {
		// TODO(aakselrod): pre-reduce to avoid overflow flakes
		tweaks = append(tweaks, internal.Rand32IntForTest(ht))
		tweakModes = append(
			tweakModes, (internal.RandIntForTest(ht, 2) == 1),
		)
	}

	secNonces := make([]*SecretNonce, 0, signerCount)
	pubNonces := make([]*PublicNonce, 0, signerCount)
	for i := range signerIds {
		secShare := dkgOutputs[signerIds[i]+1].SecShare
		require.True(ht, secShare.PubKey().IsEqual(signerShares[i]))

		extraIn := internal.Rand32IntForTest(ht)
		signerId := uint32(signerIds[i])
		secNonce, err := NonceGen(
			secShare, &signerId, threshPk, &msgBytes, extraIn[:],
		)
		require.NoError(ht, err)
		secNonces = append(secNonces, secNonce)
		pubNonces = append(pubNonces, secNonce.PubNonce())
	}

	require.Equal(ht, signerCount, len(secNonces))
	require.Equal(ht, signerCount, len(pubNonces))

	aggNonce, err := NonceAgg(pubNonces)
	require.NoError(ht, err)

	sessionCtx := &SessionContext{
		N:               n,
		T:               t,
		Ids:             signerIds,
		PubShares:       signerShares,
		ThresholdPubKey: threshPk,
		AggNonce:        aggNonce,
		Tweaks:          tweaks,
		IsXOnly:         tweakModes,
		Msg:             msgBytes,
	}
	pSigs := make([]*btcec.ModNScalar, 0, signerCount)
	for i := range signerIds {
		var (
			secShare        = dkgOutputs[signerIds[i]+1].SecShare
			secShareCleared bool
		)
		pSig, err := Sign(
			secNonces[i], secShare, signerIds[i], sessionCtx,
			func() error {
				secShareCleared = true
				return nil
			},
		)
		require.NoError(ht, err)
		require.True(ht, secShareCleared)
		require.True(ht, secNonces[i].nonce1.Key.IsZero())
		require.True(ht, secNonces[i].nonce2.Key.IsZero())
		verified, err := PartialSigVerify(
			pSig, pubNonces, n, t, signerIds, signerShares,
			threshPk, tweaks, tweakModes, msgBytes, i,
		)
		require.NoError(ht, err)
		require.True(ht, verified)
		pSigs = append(pSigs, pSig)
	}

	sig, err := PartialSigAgg(pSigs, sessionCtx)
	require.NoError(ht, err)

	// Do a verify
	tCtx, err := ThresholdPubKeyAndTweak(threshPk, tweaks, tweakModes)
	require.NoError(ht, err)
	tweakedThresholdPubKey := tCtx.GetXOnlyPubKey()

	require.True(ht, sig.Verify(msgBytes, tweakedThresholdPubKey))

}

const (
	signingTestVectorBaseDir                = "test_vectors"
	signingNonceGenTestVectorsFileName      = "nonce_gen_vectors.json"
	signingNonceAggTestVectorsFileName      = "nonce_agg_vectors.json"
	signingSignVerifyTestVectorsFileName    = "sign_verify_vectors.json"
	signingTweakTestVectorsFileName         = "tweak_vectors.json"
	signingSigAggTestVectorsFileName        = "sig_agg_vectors.json"
	signingDetSignTestVectorsFileName       = "det_sign_vectors.json"
	signingThresholdInfoTestVectorsFileName = "threshold_info_vectors.json"
)

type signingNonceGenTestCase struct {
	TCID     int      `json:"tc_id"`
	Rand     string   `json:"rand"`
	SecShare *string  `json:"secshare"`
	SignerId *uint32  `json:"signer_id"`
	PubShare *string  `json:"pubshare"`
	ThreshPK *string  `json:"thresh_pk_xonly"`
	Msg      *string  `json:"msg"`
	ExtraIn  *string  `json:"extra_in"`
	Expected []string `json:"expected"`
}

type signingNonceGenTestCases struct {
	TestCases []signingNonceGenTestCase `json:"valid_tests"`
}

func TestVectorsSigningNonceGenTest(ht *testing.T) {
	testVectorPath := path.Join(
		signingTestVectorBaseDir, signingNonceGenTestVectorsFileName,
	)
	testVectorBytes, err := os.ReadFile(testVectorPath)
	require.NoError(ht, err)

	var testCases signingNonceGenTestCases
	require.NoError(ht, json.Unmarshal(testVectorBytes, &testCases))

	for _, testCase := range testCases.TestCases {
		var (
			random   [32]byte
			secShare *btcec.PrivateKey
			pubShare *btcec.PublicKey
			threshPK *btcec.PublicKey
			msg      *[]byte
			extraIn  []byte
		)

		copy(random[:], parseHex(testCase.Rand))

		if testCase.SecShare != nil {
			//TODO(aakselrod): separate handling of pubshare
			secShare, pubShare = btcec.PrivKeyFromBytes(parseHex(
				*testCase.SecShare,
			))

			if testCase.PubShare != nil {
				require.True(ht, pubShare.IsEqual(
					parseHexPubKey(*testCase.PubShare),
				))
			}
		}

		if testCase.ThreshPK != nil {
			threshPK = parseHexXOnlyPubKey(*testCase.ThreshPK)
		}

		if testCase.Msg != nil {
			msgBytes := parseHex(*testCase.Msg)
			msg = &msgBytes
		}

		if testCase.ExtraIn != nil {
			extraIn = parseHex(*testCase.ExtraIn)
		}

		ht.Run(fmt.Sprintf("%d", testCase.TCID), func(ht *testing.T) {
			secNonce, err := nonceGen(
				&random, secShare, testCase.SignerId, threshPK,
				msg, extraIn,
			)
			require.NoError(ht, err)
			require.Equal(
				ht, parseHex(testCase.Expected[0]),
				secNonce.Bytes(),
			)
			require.Equal(
				ht, parseHex(testCase.Expected[1]),
				secNonce.PubNonce().Bytes(),
			)
		})
	}
}

type frostExpectedErrorVector struct {
	Type        string  `json:"type"`
	Message     *string `json:"message"`
	SignerIndex *int    `json:"signer_index"`
	Contrib     *string `json:"contrib"`
}

func checkFROSTVectorError(ht *testing.T, expected *frostExpectedErrorVector,
	err error) {

	require.NotNil(ht, expected)
	require.Error(ht, err)

	var eMsg string
	if expected.Message != nil {
		eMsg = *expected.Message
		require.Equal(ht, eMsg, err.Error())
	}

	switch expected.Type {
	case "ValueError":
		require.ErrorContains(ht, err, eMsg)

	case "InvalidContributionError":
		require.NotNil(ht, expected.Contrib)
		var contrib ContributionType

		switch *expected.Contrib {
		case "pubnonce":
			contrib = ContributionTypePubNonce

		case "aggnonce":
			contrib = ContributionTypeAggNonce

		case "aggothernonce":
			contrib = ContributionTypeAggOtherNonce

		case "psig":
			contrib = ContributionTypePSig
		}

		idx := -1
		if expected.SignerIndex != nil {
			idx = *expected.SignerIndex
		}

		require.ErrorIs(ht, err, ErrInvalidContribution{idx, contrib})

	default:
		ht.Fatalf("Unknown expected error type: %s, got %+v",
			expected.Type, err)
	}
}

type signingNonceAggTestCase struct {
	TCID            int                       `json:"tc_id"`
	PubNonceIndices []int                     `json:"pubnonce_indices"`
	Expected        string                    `json:"expected"`
	Error           *frostExpectedErrorVector `json:"error"`
}

type signingNonceAggTestCases struct {
	PubNonces      []string                  `json:"pubnonces"`
	ValidTestCases []signingNonceAggTestCase `json:"valid_tests"`
	ErrorTestCases []signingNonceAggTestCase `json:"error_tests"`
}

func TestVectorsSigningNonceAggTest(ht *testing.T) {
	testVectorPath := path.Join(
		signingTestVectorBaseDir, signingNonceAggTestVectorsFileName,
	)
	testVectorBytes, err := os.ReadFile(testVectorPath)
	require.NoError(ht, err)

	var testCases signingNonceAggTestCases
	require.NoError(ht, json.Unmarshal(testVectorBytes, &testCases))

	runTest := func(testCase signingNonceAggTestCase) (*PublicNonce,
		error) {

		nonces := make([]*PublicNonce, 0, len(testCase.PubNonceIndices))

		for i, nonceId := range testCase.PubNonceIndices {
			nonce, err := ParsePublicNonce(
				parseHex(testCases.PubNonces[nonceId]),
			)
			if err != nil {
				return nil, ErrInvalidContribution{
					i, ContributionTypePubNonce,
				}
			}

			nonces = append(nonces, nonce)
		}

		return NonceAgg(nonces)
	}

	for _, testCase := range testCases.ValidTestCases {
		tcid := fmt.Sprintf("valid/%d", testCase.TCID)
		ht.Run(tcid, func(ht *testing.T) {
			aggNonce, err := runTest(testCase)
			require.NoError(ht, err)
			require.Equal(
				ht, parseHex(testCase.Expected),
				aggNonce.Bytes(),
			)
		})
	}

	for _, testCase := range testCases.ErrorTestCases {
		tcid := fmt.Sprintf("error/%d", testCase.TCID)
		ht.Run(tcid, func(ht *testing.T) {
			aggNonce, err := runTest(testCase)
			require.Nil(ht, aggNonce)
			checkFROSTVectorError(ht, testCase.Error, err)
		})
	}
}

type signingSignVerifyTestCase struct {
	TCID            int                       `json:"tc_id"`
	SignerId        int                       `json:"signer_id"`
	Ids             []int                     `json:"ids"`
	PubShareIndices []int                     `json:"pubshare_indices"`
	PubNonceIndices []int                     `json:"pubnonce_indices"`
	SecShareIndex   int                       `json:"secshare_index"`
	SecNonceIndex   int                       `json:"secnonce_index"`
	AggNonce        string                    `json:"aggnonce"`
	SignerIndex     int                       `json:"signer_index"`
	PSig            string                    `json:"psig"`
	Msg             string                    `json:"msg"`
	Expected        *string                   `json:"expected"`
	Error           *frostExpectedErrorVector `json:"error"`
}

type signingSignVerifyTestGroup struct {
	TGID             string                      `json:"tg_id"`
	N                int                         `json:"n"`
	T                int                         `json:"t"`
	ThreshPK         string                      `json:"thresh_pk"`
	PubShares        []string                    `json:"pubshares"`
	PubNonces        []string                    `json:"pubnonces"`
	SecShares        []string                    `json:"secshares"`
	SecNonces        []string                    `json:"secnonces"`
	ValidTestCases   []signingSignVerifyTestCase `json:"valid_tests"`
	SignErrorTests   []signingSignVerifyTestCase `json:"sign_error_tests"`
	VerifyFailTests  []signingSignVerifyTestCase `json:"verify_fail_tests"`
	VerifyErrorTests []signingSignVerifyTestCase `json:"verify_error_tests"`
}

func TestVectorsSigningSignVerifyTest(ht *testing.T) {
	testVectorPath := path.Join(
		signingTestVectorBaseDir, signingSignVerifyTestVectorsFileName,
	)
	testVectorBytes, err := os.ReadFile(testVectorPath)
	require.NoError(ht, err)

	var tests struct {
		TestGroups []signingSignVerifyTestGroup `json:"test_groups"`
	}
	require.NoError(ht, json.Unmarshal(testVectorBytes, &tests))

	parsePubInfo := func(tg signingSignVerifyTestGroup,
		testCase signingSignVerifyTestCase) (*btcec.PublicKey,
		[]*btcec.PublicKey, []*PublicNonce, []byte, error) {

		threshPK := parseHexPubKey(tg.ThreshPK)

		pubShares := make(
			[]*btcec.PublicKey, 0,
			len(testCase.PubShareIndices),
		)
		for idx, i := range testCase.PubShareIndices {
			pubShare, err := btcec.ParsePubKey(
				parseHex(tg.PubShares[i]),
			)
			if err != nil {
				return nil, nil, nil, nil, fmt.Errorf(
					"The pubshare at index %d is not a "+
						"valid point.", idx)
			}
			pubShares = append(pubShares, pubShare)
		}

		pubNonces := make(
			[]*PublicNonce, 0, len(testCase.PubNonceIndices),
		)
		for idx, i := range testCase.PubNonceIndices {
			pubNonce, err := ParsePublicNonce(
				parseHex(tg.PubNonces[i]),
			)
			if err != nil {
				return nil, nil, nil, nil,
					ErrInvalidContribution{
						idx,
						ContributionTypePubNonce,
					}
			}
			pubNonces = append(pubNonces, pubNonce)
		}

		msg := parseHex(testCase.Msg)

		return threshPK, pubShares, pubNonces, msg, nil
	}

	runSignTest := func(tg signingSignVerifyTestGroup,
		testCase signingSignVerifyTestCase) error {

		threshPK, pubShares, pubNonces, msg, err := parsePubInfo(
			tg, testCase,
		)
		if err != nil {
			return err
		}

		var aggNonce *PublicNonce
		if len(pubNonces) > 0 {
			aggNonce, err = NonceAgg(pubNonces)
			if err != nil {
				return err
			}
		}
		testAggNonce, err := ParseAggNonce(
			parseHex(testCase.AggNonce),
		)
		if err != nil {
			return err
		}

		sessionCtx := &SessionContext{
			N:               tg.N,
			T:               tg.T,
			Ids:             testCase.Ids,
			PubShares:       pubShares,
			ThresholdPubKey: threshPK,
			AggNonce:        testAggNonce,
			Msg:             parseHex(testCase.Msg),
		}

		secNonce, err := ParseSecretNonce(
			parseHex(tg.SecNonces[testCase.SecNonceIndex]),
		)
		if err != nil {
			return err
		}

		secShare, err := internal.ParsePrivKeyNonZeroChecked(
			parseHex(tg.SecShares[testCase.SecShareIndex]),
		)
		if err != nil {
			return errSignersSecretShareValue
		}

		var secNonceCleared bool
		pSig, err := Sign(
			secNonce, secShare, testCase.SignerId, sessionCtx,
			func() error {
				secNonceCleared = true
				return nil
			},
		)
		if err != nil {
			return err
		}
		require.True(ht, secNonceCleared)
		require.True(ht, secNonce.nonce1.Key.IsZero())
		require.True(ht, secNonce.nonce2.Key.IsZero())
		require.EqualValues(
			ht, parseHex(*testCase.Expected), pSig.Bytes(),
		)
		if aggNonce != nil {
			require.EqualValues(ht, testAggNonce, aggNonce)
		}

		// If we don't have the list of public shares, we can't verify
		// the partial signature, so we check that the test provides it
		// first.
		if len(pubShares) != 0 {
			verified, err := PartialSigVerify(
				pSig, pubNonces, tg.N, tg.T, testCase.Ids,
				pubShares, threshPK, nil, nil, msg,
				slices.Index(testCase.Ids, testCase.SignerId),
			)
			require.NoError(ht, err)
			require.True(ht, verified)
		}

		return nil
	}

	runVerifyTest := func(tg signingSignVerifyTestGroup,
		testCase signingSignVerifyTestCase) (bool, error) {

		threshPK, pubShares, pubNonces, msg, err := parsePubInfo(
			tg, testCase,
		)
		if err != nil {
			return false, err
		}

		var pSig = new(btcec.ModNScalar)
		pSig.SetByteSlice(parseHex(testCase.PSig))

		return PartialSigVerify(
			pSig, pubNonces, tg.N, tg.T, testCase.Ids, pubShares,
			threshPK, nil, nil, msg,
			slices.Index(testCase.Ids, testCase.SignerIndex),
		)
	}

	for _, tg := range tests.TestGroups {
		ht.Run(tg.TGID, func(ht *testing.T) {
			for _, testCase := range tg.ValidTestCases {
				tcid := fmt.Sprintf(
					"valid/%d", testCase.TCID,
				)
				ht.Run(tcid, func(ht *testing.T) {
					err := runSignTest(tg, testCase)
					require.NoError(ht, err)
				})
			}

			for _, testCase := range tg.SignErrorTests {
				tcid := fmt.Sprintf(
					"sign error/%d", testCase.TCID,
				)
				ht.Run(tcid, func(ht *testing.T) {
					err := runSignTest(tg, testCase)
					checkFROSTVectorError(
						ht, testCase.Error, err,
					)
				})
			}

			for _, testCase := range tg.VerifyFailTests {
				tcid := fmt.Sprintf(
					"validate fail/%d", testCase.TCID,
				)
				ht.Run(tcid, func(ht *testing.T) {
					v, err := runVerifyTest(tg, testCase)
					require.NoError(ht, err)
					require.False(ht, v)
				})
			}

			for _, testCase := range tg.VerifyErrorTests {
				tcid := fmt.Sprintf(
					"validate error/%d", testCase.TCID,
				)
				ht.Run(tcid, func(ht *testing.T) {
					v, err := runVerifyTest(tg, testCase)
					require.False(ht, v)
					checkFROSTVectorError(
						ht, testCase.Error, err,
					)
				})
			}
		})
	}
}

type signingTweakTestCase struct {
	TCID            int                       `json:"tc_id"`
	SignerId        int                       `json:"signer_id"`
	Ids             []int                     `json:"ids"`
	PubShareIndices []int                     `json:"pubshare_indices"`
	PubNonceIndices []int                     `json:"pubnonce_indices"`
	SecShareIndex   int                       `json:"secshare_index"`
	SecNonceIndex   int                       `json:"secnonce_index"`
	AggNonce        string                    `json:"aggnonce"`
	Msg             string                    `json:"msg"`
	TweakIndices    []int                     `json:"tweak_indices"`
	IsXOnly         []bool                    `json:"is_xonly"`
	Expected        string                    `json:"expected"`
	Error           *frostExpectedErrorVector `json:"error"`
}

type signingTweakTestGroup struct {
	TGID           string                 `json:"tg_id"`
	N              int                    `json:"n"`
	T              int                    `json:"t"`
	ThreshPK       string                 `json:"thresh_pk"`
	PubShares      []string               `json:"pubshares"`
	PubNonces      []string               `json:"pubnonces"`
	SecShares      []string               `json:"secshares"`
	SecNonces      []string               `json:"secnonces"`
	Tweaks         []string               `json:"tweaks"`
	ValidTestCases []signingTweakTestCase `json:"valid_tests"`
	ErrorTestCases []signingTweakTestCase `json:"error_tests"`
}

func TestVectorsSigningTweakTest(ht *testing.T) {
	testVectorPath := path.Join(
		signingTestVectorBaseDir, signingTweakTestVectorsFileName,
	)
	testVectorBytes, err := os.ReadFile(testVectorPath)
	require.NoError(ht, err)

	var tests struct {
		TestGroups []signingTweakTestGroup `json:"test_groups"`
	}
	require.NoError(ht, json.Unmarshal(testVectorBytes, &tests))

	runTest := func(tg signingTweakTestGroup,
		testCase signingTweakTestCase) error {

		threshPK := parseHexPubKey(tg.ThreshPK)

		pubShares := make(
			[]*btcec.PublicKey, 0, len(testCase.PubShareIndices),
		)
		for _, i := range testCase.PubShareIndices {
			pubShares = append(pubShares, parseHexPubKey(
				tg.PubShares[i],
			))
		}

		pubNonces := make(
			[]*PublicNonce, 0, len(testCase.PubNonceIndices),
		)
		for _, i := range testCase.PubNonceIndices {
			pubNonce, err := ParsePublicNonce(
				parseHex(tg.PubNonces[i]),
			)
			if err != nil {
				return err
			}
			pubNonces = append(pubNonces, pubNonce)
		}

		tweaks := make([]*[32]byte, len(testCase.TweakIndices))
		for i, tweakIdx := range testCase.TweakIndices {
			tweak := parseHex(tg.Tweaks[tweakIdx])
			if len(tweak) != 32 {
				return errTweakLength
			}

			tweaks[i] = new([32]byte)
			copy(tweaks[i][:], tweak)
		}

		var aggNonce *PublicNonce
		if len(pubNonces) > 0 {
			aggNonce, err = NonceAgg(pubNonces)
			if err != nil {
				return err
			}
		}
		testAggNonce, err := ParseAggNonce(
			parseHex(testCase.AggNonce),
		)
		if err != nil {
			return err
		}

		sessionCtx := &SessionContext{
			N:               tg.N,
			T:               tg.T,
			Ids:             testCase.Ids,
			PubShares:       pubShares,
			ThresholdPubKey: threshPK,
			AggNonce:        aggNonce,
			Msg:             parseHex(testCase.Msg),
			Tweaks:          tweaks,
			IsXOnly:         testCase.IsXOnly,
		}

		secNonce, err := ParseSecretNonce(
			parseHex(tg.SecNonces[testCase.SecNonceIndex]),
		)
		if err != nil {
			return err
		}

		secShare, err := internal.ParsePrivKeyNonZeroChecked(
			parseHex(tg.SecShares[testCase.SecShareIndex]),
		)
		if err != nil {
			return errSignersSecretShareValue
		}

		var secNonceCleared bool
		pSig, err := Sign(
			secNonce, secShare, testCase.SignerId, sessionCtx,
			func() error {
				secNonceCleared = true
				return nil
			},
		)
		if err != nil {
			return err
		}
		if !(secNonceCleared && secNonce.nonce1.Key.IsZero() &&
			secNonce.nonce2.Key.IsZero()) {
			return errors.New("secnonce not cleared")
		}
		verified, err := PartialSigVerify(
			pSig, pubNonces, tg.N, tg.T, testCase.Ids, pubShares,
			threshPK, tweaks, testCase.IsXOnly,
			parseHex(testCase.Msg),
			slices.Index(
				testCase.Ids, testCase.SignerId,
			),
		)
		if err != nil {
			return err
		}
		if !verified {
			return errors.New("partial signature verification " +
				"failed")
		}
		pSigBytes := pSig.Bytes()
		if !bytes.Equal(parseHex(testCase.Expected), pSigBytes[:]) {
			return errors.New("partial signature doesn't match " +
				"expected")
		}
		if aggNonce != nil &&
			!(testAggNonce.nonce1.IsEqual(aggNonce.nonce1) &&
				testAggNonce.nonce2.IsEqual(aggNonce.nonce2)) {

			return errors.New("aggregate nonce doesn't match " +
				"expected")
		}

		return nil
	}

	for _, tg := range tests.TestGroups {
		ht.Run(tg.TGID, func(ht *testing.T) {
			for _, testCase := range tg.ValidTestCases {
				tcid := fmt.Sprintf("valid/%d", testCase.TCID)
				ht.Run(tcid, func(ht *testing.T) {
					err := runTest(tg, testCase)
					require.NoError(ht, err)
				})
			}

			for _, testCase := range tg.ErrorTestCases {
				tcid := fmt.Sprintf("error/%d", testCase.TCID)
				ht.Run(tcid, func(ht *testing.T) {
					err := runTest(tg, testCase)
					checkFROSTVectorError(
						ht, testCase.Error, err,
					)
				})
			}
		})
	}
}

type signingSigAggTestCase struct {
	TCID            int                       `json:"tc_id"`
	Ids             []int                     `json:"ids"`
	PubShareIndices []int                     `json:"pubshare_indices"`
	AggNonce        string                    `json:"aggnonce"`
	TweakIndices    []int                     `json:"tweak_indices"`
	IsXOnly         []bool                    `json:"is_xonly"`
	PSigs           []string                  `json:"psigs"`
	Msg             string                    `json:"msg"`
	Expected        string                    `json:"expected"`
	Error           *frostExpectedErrorVector `json:"error"`
}

type signingSigAggTestGroup struct {
	TGID           string                  `json:"tg_id"`
	N              int                     `json:"n"`
	T              int                     `json:"t"`
	ThreshPK       string                  `json:"thresh_pk"`
	PubShares      []string                `json:"pubshares"`
	Tweaks         []string                `json:"tweaks"`
	ValidTestCases []signingSigAggTestCase `json:"valid_tests"`
	ErrorTestCases []signingSigAggTestCase `json:"error_tests"`
}

func TestVectorsSigningSigAggTest(ht *testing.T) {
	testVectorPath := path.Join(
		signingTestVectorBaseDir, signingSigAggTestVectorsFileName,
	)
	testVectorBytes, err := os.ReadFile(testVectorPath)
	require.NoError(ht, err)

	var tests struct {
		TestGroups []signingSigAggTestGroup `json:"test_groups"`
	}
	require.NoError(ht, json.Unmarshal(testVectorBytes, &tests))

	runTest := func(tg signingSigAggTestGroup,
		testCase signingSigAggTestCase) error {

		threshPK := parseHexPubKey(tg.ThreshPK)

		pubShares := make(
			[]*btcec.PublicKey, 0, len(testCase.PubShareIndices),
		)
		for _, i := range testCase.PubShareIndices {
			pubShares = append(
				pubShares, parseHexPubKey(tg.PubShares[i]),
			)
		}

		aggNonce, err := ParseAggNonce(parseHex(testCase.AggNonce))
		if err != nil {
			return err
		}

		tweaks := make([]*[32]byte, len(testCase.TweakIndices))
		for i, tweakIdx := range testCase.TweakIndices {
			tweak := parseHex(tg.Tweaks[tweakIdx])
			if len(tweak) != 32 {
				return errTweakLength
			}

			tweaks[i] = new([32]byte)
			copy(tweaks[i][:], tweak)
		}

		if len(tweaks) != len(testCase.IsXOnly) {
			return errors.New("lists of tweaks and tweak modes " +
				"must be same length")
		}

		pSigs := make([]*btcec.ModNScalar, 0, len(testCase.PSigs))
		for i, pSigHex := range testCase.PSigs {
			pSig := new(btcec.ModNScalar)
			overflows := pSig.SetByteSlice(parseHex(pSigHex))
			if overflows {
				return ErrInvalidContribution{
					i, ContributionTypePSig,
				}
			}

			pSigs = append(pSigs, pSig)
		}

		expected := parseHex(testCase.Expected)

		msg := parseHex(testCase.Msg)

		sessionCtx := &SessionContext{
			N:               tg.N,
			T:               tg.T,
			Ids:             testCase.Ids,
			PubShares:       pubShares,
			ThresholdPubKey: threshPK,
			AggNonce:        aggNonce,
			Tweaks:          tweaks,
			IsXOnly:         testCase.IsXOnly,
			Msg:             msg,
		}

		sig, err := PartialSigAgg(pSigs, sessionCtx)
		if err != nil {
			return err
		}
		if !bytes.Equal(expected, sig.Serialize()) {
			return errors.New("aggregated signature doesn't " +
				"match expected")
		}

		tweakCtx, err := ThresholdPubKeyAndTweak(
			threshPK, tweaks, testCase.IsXOnly,
		)
		if err != nil {
			return err
		}

		if !sig.Verify(msg, tweakCtx.GetXOnlyPubKey()) {
			return errors.New("invalid aggregate signature for " +
				"message and tweaked threshold public key")
		}

		return nil
	}

	for _, tg := range tests.TestGroups {
		ht.Run(tg.TGID, func(ht *testing.T) {
			for _, testCase := range tg.ValidTestCases {
				tcid := fmt.Sprintf("valid/%d", testCase.TCID)
				ht.Run(tcid, func(ht *testing.T) {
					err := runTest(tg, testCase)
					require.NoError(ht, err)
				})
			}

			for _, testCase := range tg.ErrorTestCases {
				tcid := fmt.Sprintf("error/%d", testCase.TCID)
				ht.Run(tcid, func(ht *testing.T) {
					err := runTest(tg, testCase)
					checkFROSTVectorError(
						ht, testCase.Error, err,
					)
				})
			}
		})
	}
}

type signingDetSignTestCase struct {
	TCID            int                       `json:"tc_id"`
	SignerId        int                       `json:"signer_id"`
	Ids             []int                     `json:"ids"`
	PubShareIndices []int                     `json:"pubshare_indices"`
	SecShareIndex   int                       `json:"secshare_index"`
	AggOtherNonce   string                    `json:"aggothernonce"`
	AuxRand         string                    `json:"aux_rand"`
	Msg             string                    `json:"msg"`
	Tweaks          []string                  `json:"tweaks"`
	IsXOnly         []bool                    `json:"is_xonly"`
	Expected        []string                  `json:"expected"`
	Error           *frostExpectedErrorVector `json:"error"`
}

type signingDetSignTestGroup struct {
	TGID           string                   `json:"tg_id"`
	N              int                      `json:"n"`
	T              int                      `json:"t"`
	ThreshPK       string                   `json:"thresh_pk"`
	PubShares      []string                 `json:"pubshares"`
	SecShares      []string                 `json:"secshares"`
	ValidTestCases []signingDetSignTestCase `json:"valid_tests"`
	ErrorTestCases []signingDetSignTestCase `json:"error_tests"`
}

func TestVectorsSigningDetSignTest(ht *testing.T) {
	testVectorPath := path.Join(
		signingTestVectorBaseDir, signingDetSignTestVectorsFileName,
	)
	testVectorBytes, err := os.ReadFile(testVectorPath)
	require.NoError(ht, err)

	var tests struct {
		TestGroups []signingDetSignTestGroup `json:"test_groups"`
	}
	require.NoError(ht, json.Unmarshal(testVectorBytes, &tests))

	runTest := func(tg signingDetSignTestGroup,
		testCase signingDetSignTestCase) (*PublicNonce,
		*btcec.ModNScalar, error) {

		threshPK := parseHexPubKey(tg.ThreshPK)

		pubShares := make(
			[]*btcec.PublicKey, 0, len(testCase.PubShareIndices),
		)
		for idx, i := range testCase.PubShareIndices {
			pubShare, err := btcec.ParsePubKey(
				parseHex(tg.PubShares[i]),
			)
			if err != nil {
				return nil, nil, fmt.Errorf(
					"The pubshare at index %d is not a "+
						"valid point.", idx)
			}
			pubShares = append(pubShares, pubShare)
		}

		secShare, err := internal.ParsePrivKeyNonZeroChecked(
			parseHex(tg.SecShares[testCase.SecShareIndex]),
		)
		if err != nil {
			return nil, nil, errSignersSecretShareValue
		}

		tweaks := make([]*[32]byte, len(testCase.Tweaks))
		for i, tweakHex := range testCase.Tweaks {
			tweak := parseHex(tweakHex)
			if len(tweak) != 32 {
				return nil, nil, errTweakLength
			}

			tweaks[i] = new([32]byte)
			copy(tweaks[i][:], tweak)
		}

		var aggOtherNonce *PublicNonce
		if len(testCase.AggOtherNonce) != 0 {
			aggOtherNonce, err = ParseAggNonce(
				parseHex(testCase.AggOtherNonce),
			)
			if err != nil {
				return nil, nil,
					ErrInvalidContribution{
						-1,
						ContributionTypeAggOtherNonce,
					}
			}
		}

		msg := parseHex(testCase.Msg)

		auxRand := parseHex(testCase.AuxRand)

		pubNonce, pSig, err := DeterministicSign(
			secShare, testCase.SignerId, aggOtherNonce, tg.N, tg.T,
			testCase.Ids, pubShares, threshPK, tweaks,
			testCase.IsXOnly, msg, auxRand,
		)
		if err != nil {
			return nil, nil, err
		}

		aggNonce := pubNonce
		if aggOtherNonce != nil {
			aggNonce, err = NonceAgg(
				[]*PublicNonce{aggOtherNonce, pubNonce},
			)
			if err != nil {
				return nil, nil, err
			}
		}

		myPubShare, err := btcec.ParsePubKey(parseHex(
			tg.PubShares[testCase.SignerId],
		))
		if err != nil {
			return nil, nil, err
		}
		if !myPubShare.IsEqual(secShare.PubKey()) {
			return nil, nil, errors.New("my pubshare isn't " +
				"equal to my secshare's pubkey")
		}

		sessionCtx := &SessionContext{
			N:               tg.N,
			T:               tg.T,
			Ids:             testCase.Ids,
			PubShares:       pubShares,
			ThresholdPubKey: threshPK,
			AggNonce:        aggNonce,
			Tweaks:          tweaks,
			IsXOnly:         testCase.IsXOnly,
			Msg:             msg,
		}

		verified, err := partialSigVerify(
			pSig, testCase.SignerId, pubNonce, myPubShare,
			sessionCtx,
		)
		if err != nil {
			return nil, nil, err
		}
		if !verified {
			return nil, nil, errors.New("partial sig " +
				"verification failed")
		}

		return pubNonce, pSig, nil
	}

	for _, tg := range tests.TestGroups {
		ht.Run(tg.TGID, func(ht *testing.T) {
			for _, testCase := range tg.ValidTestCases {
				tcid := fmt.Sprintf("valid/%d", testCase.TCID)
				ht.Run(tcid, func(ht *testing.T) {
					pubNonce, pSig, err := runTest(
						tg, testCase,
					)
					require.NoError(ht, err)
					require.Equal(
						ht, parseHex(
							testCase.Expected[0],
						), pubNonce.Bytes(),
					)
					require.EqualValues(
						ht, parseHex(
							testCase.Expected[1],
						), pSig.Bytes(),
					)
				})
			}

			for _, testCase := range tg.ErrorTestCases {
				tcid := fmt.Sprintf("error/%d", testCase.TCID)
				ht.Run(tcid, func(ht *testing.T) {
					pubNonce, pSig, err := runTest(
						tg, testCase,
					)
					require.Nil(ht, pubNonce)
					require.Nil(ht, pSig)
					checkFROSTVectorError(
						ht, testCase.Error, err,
					)
				})
			}
		})
	}
}

type signingThresholdInfoTestCase struct {
	TCID            int                       `json:"tc_id"`
	T               int                       `json:"t"`
	ThreshPK        *string                   `json:"thresh_pk"`
	PubShareIndices []*int                    `json:"pubshare_indices"`
	Error           *frostExpectedErrorVector `json:"error"`
}

type signingThresholdInfoTestGroup struct {
	TGID           string                         `json:"tg_id"`
	PubShares      []string                       `json:"pubshares"`
	ValidTestCases []signingThresholdInfoTestCase `json:"valid_tests"`
	ErrorTestCases []signingThresholdInfoTestCase `json:"error_tests"`
}

func TestVectorsThresholdInfoTest(ht *testing.T) {
	testVectorPath := path.Join(
		signingTestVectorBaseDir,
		signingThresholdInfoTestVectorsFileName,
	)
	testVectorBytes, err := os.ReadFile(testVectorPath)
	require.NoError(ht, err)

	var tests struct {
		TestGroups []signingThresholdInfoTestGroup `json:"test_groups"`
	}
	require.NoError(ht, json.Unmarshal(testVectorBytes, &tests))

	runTest := func(tg signingThresholdInfoTestGroup,
		testCase signingThresholdInfoTestCase) error {

		thresholdInfo := &ThresholdInfo{T: testCase.T}
		for idx, i := range testCase.PubShareIndices {
			if i == nil {
				thresholdInfo.PubShares = append(
					thresholdInfo.PubShares, nil,
				)
				continue
			}

			pubShare, err := btcec.ParsePubKey(
				parseHex(tg.PubShares[*i]),
			)
			if err != nil {
				return fmt.Errorf("The pubshare at index "+
					"%d is not a valid point.", idx)
			}
			thresholdInfo.PubShares = append(
				thresholdInfo.PubShares, pubShare,
			)
		}

		threshPK, err := btcec.ParsePubKey(parseHex(*testCase.ThreshPK))
		if err != nil {
			return errors.New("The thresh_pk is not a valid point.")
		}

		thresholdInfo.ThresholdPubKey = threshPK

		return ValidateThresholdInfo(thresholdInfo)
	}

	for _, tg := range tests.TestGroups {
		ht.Run(tg.TGID, func(ht *testing.T) {
			for _, testCase := range tg.ValidTestCases {
				tcid := fmt.Sprintf("valid/%d", testCase.TCID)
				ht.Run(tcid, func(ht *testing.T) {
					err := runTest(tg, testCase)
					require.NoError(ht, err)
				})
			}

			for _, testCase := range tg.ErrorTestCases {
				tcid := fmt.Sprintf("error/%d", testCase.TCID)
				ht.Run(tcid, func(ht *testing.T) {
					err := runTest(tg, testCase)
					checkFROSTVectorError(
						ht, testCase.Error, err,
					)
				})
			}
		})
	}
}

func RandSignersForTest(ht *testing.T, pubshares []*btcec.PublicKey, t int) (
	[]int, []*btcec.PublicKey) {

	n := len(pubshares)
	require.True(ht, t <= n)

	numSigners := internal.RandIntForTest(ht, n-t+1) + t

	ids := make([]int, 0, n)
	for i := range n {
		ids = append(ids, i)
	}
	for _ = range n - numSigners {
		idx := internal.RandIntForTest(ht, len(ids))
		ids = slices.Delete(ids, idx, idx+1)
	}

	require.Equal(ht, numSigners, len(ids))

	signerShares := make([]*btcec.PublicKey, 0, numSigners)

	for _, id := range ids {
		signerShares = append(signerShares, pubshares[id])
	}

	return ids, signerShares
}

func parseHexXOnlyPubKey(str string) *btcec.PublicKey {
	key, err := schnorr.ParsePubKey(parseHex(str))
	if err != nil {
		panic(err)
	}

	return key
}

func parseHexPubKey(str string) *btcec.PublicKey {
	key, err := btcec.ParsePubKey(parseHex(str))
	if err != nil {
		panic(err)
	}

	return key
}

func parseHex(msg string) []byte {
	b, err := hex.DecodeString(msg)
	if err != nil {
		panic(err)
	}

	return b
}
