//go:build kind_e2e

package idbroker_e2e_test

import "github.com/stacklok/mecatl/e2e/k8s/k8se2e"

// The suite's names for what it shares with ../ through k8se2e.
const (
	agentComponent      = k8se2e.AgentComponent
	agentPodPort        = k8se2e.AgentPodPort
	gatewayFixtureImage = k8se2e.GatewayFixtureImage
	dexPass             = k8se2e.DexPass
	aliceEmail          = k8se2e.AliceEmail
	bobEmail            = k8se2e.BobEmail
)

var (
	ginkgoSuiteCtx           = k8se2e.SuiteCtx
	shortCtx                 = k8se2e.ShortCtx
	boundedCommandOutput     = k8se2e.BoundedCommandOutput
	runCmd                   = k8se2e.RunCmd
	runCmdQuiet              = k8se2e.RunCmdQuiet
	repoRoot                 = k8se2e.RepoRoot
	formatBody               = k8se2e.FormatBody
	kubectlApplyStdin        = k8se2e.KubectlApplyStdin
	portForwardResourceIn    = k8se2e.PortForwardResourceIn
	defaultSessionCreateBody = k8se2e.DefaultSessionCreateBody
)
