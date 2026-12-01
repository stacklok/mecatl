//go:build kind_e2e

// Package idbroker_e2e_test is the identity broker's Kind end-to-end suite:
// the hosted AS-1 release, its embedded gateway, and the reference audit
// collector it delivers records through. It shares the cluster lifecycle and
// helpers with ../ through k8se2e, and runs after or before that package,
// never alongside it, since both use the one mecatl-e2e cluster.
package idbroker_e2e_test

import (
	"testing"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/stacklok/mecatl/e2e/k8s/k8se2e"
)

// TestIdentityBrokerKindE2E is the ginkgo entry point. It is gated behind the
// kind_e2e build tag, so `task test` (no tag) never compiles or runs it.
func TestIdentityBrokerKindE2E(t *testing.T) {
	gomega.RegisterFailHandler(ginkgo.Fail)
	ginkgo.RunSpecs(t, "mecatl identity broker kind e2e suite")
}

// BeforeSuite creates the cluster and loads the two images the hosted AS-1
// release runs: mecak8s and the gateway fixture. The release installs its own
// chart, Redis, and Dex in its own namespace.
var _ = ginkgo.BeforeSuite(func() {
	k8se2e.RequireTools()

	ginkgo.By("creating the kind cluster")
	k8se2e.KindCreateCluster()

	ginkgo.By("building the mecak8s and gateway fixture images with ko")
	k8se2e.KoBuildMecak8sImage()
	k8se2e.KoBuildGatewayFixtureImage()

	ginkgo.By("saving the images to tarballs + loading them into the kind node")
	k8se2e.SaveAndLoadImage(k8se2e.E2EImageRef)
	k8se2e.SaveAndLoadImage(k8se2e.GatewayFixtureImage)
})

// AfterSuite tears the cluster down unconditionally (even on failure) so a
// failed run does not leak a kind cluster, and stops any in-flight
// port-forward or kubectl command first.
var _ = ginkgo.AfterSuite(func() {
	k8se2e.CancelSuite()
	ginkgo.By("deleting the kind cluster")
	k8se2e.KindDeleteCluster()
})
