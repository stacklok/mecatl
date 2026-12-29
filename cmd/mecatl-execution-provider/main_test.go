package main

import (
	"flag"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/internal/adapter/kubernetes/provider"
)

func TestKeepaliveGraceOutlastsTheLongestCommand(t *testing.T) {
	grace := serverKeepalive().MaxConnectionAgeGrace
	if grace < provider.MaxCommandDuration+time.Minute {
		t.Fatalf("grace %v cannot finish a %v command started as the connection ages out",
			grace, provider.MaxCommandDuration)
	}
}

func TestProviderStartupRequiresTheTemplatesConfigMap(t *testing.T) {
	oldFlags, oldArgs := flag.CommandLine, os.Args
	t.Cleanup(func() { flag.CommandLine, os.Args = oldFlags, oldArgs })
	flag.CommandLine = flag.NewFlagSet("execution-provider-test", flag.ContinueOnError)
	os.Args = []string{
		"execution-provider",
		"--namespace=ns",
		"--executor-service-account=executor",
		"--security-manifest-configmap=security-manifest",
		"--executor-client-uri=spiffe://mecatl.test/provider",
		"--executor-ca-secret=roots",
		"--executor-trust-configmap=trust",
		"--executor-image=" + testExecutorImage,
	}
	if err := run(); err == nil || !strings.Contains(err.Error(), "required identity") {
		t.Fatalf("provider started without a templates ConfigMap: %v", err)
	}
}

func TestProviderStartupRequiresExecutorTrust(t *testing.T) {
	oldFlags, oldArgs := flag.CommandLine, os.Args
	t.Cleanup(func() { flag.CommandLine, os.Args = oldFlags, oldArgs })
	flag.CommandLine = flag.NewFlagSet("execution-provider-test", flag.ContinueOnError)
	os.Args = []string{
		"execution-provider",
		"--namespace=ns",
		"--executor-service-account=executor",
		"--security-manifest-configmap=security-manifest",
	}
	if err := run(); err == nil || !strings.Contains(err.Error(), "--executor-client-uri") {
		t.Fatalf("provider started without executor trust: %v", err)
	}
}

func TestProviderPolicyRecheckInterval(t *testing.T) {
	for _, tc := range []struct {
		arg     string
		refused bool
	}{
		{arg: "", refused: false},
		{arg: "--policy-recheck-interval=500ms", refused: true},
		{arg: "--policy-recheck-interval=2m", refused: true},
	} {
		oldFlags, oldArgs := flag.CommandLine, os.Args
		flag.CommandLine = flag.NewFlagSet("execution-provider-test", flag.ContinueOnError)
		os.Args = []string{
			"execution-provider",
			"--namespace=ns",
			"--executor-service-account=executor",
			"--security-manifest-configmap=security-manifest",
			"--templates-configmap=templates",
			"--executor-client-uri=spiffe://mecatl.test/provider",
			"--executor-ca-secret=roots",
			"--executor-trust-configmap=trust",
			"--executor-image=" + testExecutorImage,
		}
		if tc.arg != "" {
			os.Args = append(os.Args, tc.arg)
		}
		err := run()
		recheck := flag.CommandLine.Lookup("policy-recheck-interval")
		flag.CommandLine, os.Args = oldFlags, oldArgs
		if recheck == nil || recheck.DefValue != "10s" {
			t.Fatalf("policy recheck default = %v", recheck)
		}
		refused := err != nil && strings.Contains(err.Error(), "--policy-recheck-interval")
		if refused != tc.refused {
			t.Fatalf("%q: run() = %v", tc.arg, err)
		}
	}
}

func TestProviderStartupRejectsInvalidExecutorKeepalive(t *testing.T) {
	oldFlags, oldArgs := flag.CommandLine, os.Args
	t.Cleanup(func() { flag.CommandLine, os.Args = oldFlags, oldArgs })
	for _, arg := range []string{
		"--executor-keepalive-interval=500ms",
		"--executor-keepalive-timeout=11m",
	} {
		flag.CommandLine = flag.NewFlagSet("execution-provider-test", flag.ContinueOnError)
		os.Args = []string{"execution-provider", arg}
		if err := run(); err == nil || !strings.Contains(err.Error(), "keepalive") {
			t.Fatalf("%s: err = %v", arg, err)
		}
	}
}

const testExecutorImage = "registry.test/mecatl-executor@sha256:" +
	"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

func TestProviderStartupRequiresADigestPinnedExecutorImage(t *testing.T) {
	oldFlags, oldArgs := flag.CommandLine, os.Args
	t.Cleanup(func() { flag.CommandLine, os.Args = oldFlags, oldArgs })
	for _, image := range []string{
		"",
		"registry.test/mecatl-executor:v1",
		"registry.test/mecatl-executor@sha256:abc",
		testExecutorImage + " ",
	} {
		flag.CommandLine = flag.NewFlagSet("execution-provider-test", flag.ContinueOnError)
		os.Args = []string{
			"execution-provider",
			"--namespace=ns",
			"--executor-service-account=executor",
			"--security-manifest-configmap=security-manifest",
			"--executor-client-uri=spiffe://mecatl.test/provider",
			"--executor-ca-secret=roots",
			"--executor-trust-configmap=trust",
			"--executor-image=" + image,
		}
		if err := run(); err == nil || !strings.Contains(err.Error(), "--executor-image") {
			t.Fatalf("%q: err = %v", image, err)
		}
	}
}
