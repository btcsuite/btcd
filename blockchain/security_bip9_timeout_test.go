package blockchain

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain/internal/testhelper"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/stretchr/testify/require"
)

// TestBIP9FinalWindowChain checks the timeout boundary through accepted
// blocks and a real deployment clock rather than a synthetic checker.
func TestBIP9FinalWindowChain(t *testing.T) {
	for _, votes := range []int{5, 6} {
		name := "under-threshold"
		want := ThresholdFailed
		if votes == 6 {
			name = "locked-in"
			want = ThresholdLockedIn
		}
		t.Run(name, func(t *testing.T) {
			baseTime := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
			params := chaincfg.RegressionNetParams
			params.MinerConfirmationWindow = 6
			params.RuleChangeActivationThreshold = 6
			params.Deployments[chaincfg.DeploymentCSV] =
				chaincfg.ConsensusDeployment{
					BitNumber: 5,
					DeploymentStarter: chaincfg.NewMedianTimeDeploymentStarter(
						time.Time{}),
					DeploymentEnder: chaincfg.NewMedianTimeDeploymentEnder(
						baseTime.Add(5 * time.Second)),
				}

			chain, tearDown, err := chainSetup(
				"TestBIP9FinalWindowChain-"+name, &params)
			require.NoError(t, err)
			t.Cleanup(tearDown)
			prev := btcutil.NewBlock(params.GenesisBlock)
			prev.SetHeight(0)
			for height := 1; height <= 11; height++ {
				block, _, err := newBlock(chain, prev, nil)
				require.NoError(t, err)
				block.MsgBlock().Header.Timestamp = baseTime.Add(
					time.Duration(height-1) * time.Second)
				block.MsgBlock().Header.Version = vbTopBits
				if height >= 6 && height < 6+votes {
					block.MsgBlock().Header.Version |= 1 << 5
				}
				require.True(t, testhelper.SolveBlock(&block.MsgBlock().Header))
				_, orphan, err := chain.ProcessBlock(block, BFNone)
				require.NoError(t, err)
				require.False(t, orphan)
				prev = block
			}
			checker := deploymentChecker{
				deployment: &chain.chainParams.Deployments[chaincfg.DeploymentCSV],
				chain:      chain,
			}
			require.False(t, checker.HasEnded(chain.bestChain.NodeByHeight(5)))
			require.True(t, checker.HasEnded(chain.bestChain.Tip()))

			state, err := chain.ThresholdState(chaincfg.DeploymentCSV)
			require.NoError(t, err)
			require.Equal(t, want, state)
		})
	}
}
