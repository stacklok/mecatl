//go:build kind_e2e

package k8s_e2e_test

import "github.com/stacklok/mecatl/e2e/k8s/k8se2e"

// The suite's names for what it shares with the identity broker's suite
// (../idbroker) through k8se2e.
const (
	kindClusterName = k8se2e.KindClusterName
	agentComponent  = k8se2e.AgentComponent
	agentPodPort    = k8se2e.AgentPodPort
	e2eImageRef     = k8se2e.E2EImageRef
	dexPass         = k8se2e.DexPass
	aliceEmail      = k8se2e.AliceEmail
	bobEmail        = k8se2e.BobEmail
)

// boundedDrainWriter captures the first Limit bytes and drains the rest.
type boundedDrainWriter = k8se2e.BoundedDrainWriter

var (
	requireTools             = k8se2e.RequireTools
	kindCreateCluster        = k8se2e.KindCreateCluster
	kindDeleteCluster        = k8se2e.KindDeleteCluster
	koBuildMecak8sImage      = k8se2e.KoBuildMecak8sImage
	saveAndLoadImage         = k8se2e.SaveAndLoadImage
	ginkgoSuiteCtx           = k8se2e.SuiteCtx
	suiteCancel              = k8se2e.CancelSuite
	shortCtx                 = k8se2e.ShortCtx
	boundedCommandOutput     = k8se2e.BoundedCommandOutput
	runCmd                   = k8se2e.RunCmd
	runCmdQuiet              = k8se2e.RunCmdQuiet
	repoRoot                 = k8se2e.RepoRoot
	formatBody               = k8se2e.FormatBody
	kubectlApplyStdin        = k8se2e.KubectlApplyStdin
	portForwardResourceIn    = k8se2e.PortForwardResourceIn
	freeLocalPort            = k8se2e.FreeLocalPort
	containerRuntime         = k8se2e.ContainerRuntime
	defaultSessionCreateBody = k8se2e.DefaultSessionCreateBody
)
