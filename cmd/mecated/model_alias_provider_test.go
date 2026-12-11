package main

import (
	"context"
	"testing"

	"github.com/stacklok/mecatl/internal/app"
)

func TestModelAliasProviderPairReachesAppConfig(t *testing.T) {
	cfg, err := parseFlags([]string{"--model-alias-provider", "fast=mock", "--model-alias", "fast=opaque/id"})
	if err != nil {
		t.Fatal(err)
	}

	appCfg := appConfig(cfg, nil, nil, nil, nil, nil)
	target, ok := appCfg.ModelAliasTargets["fast"]
	if !ok || target.ProviderID != "mock" || target.Model != "opaque/id" {
		t.Fatalf("ModelAliasTargets[fast] = %+v, %v; want mock/opaque/id", target, ok)
	}
	if _, ok := appCfg.ModelAliases["fast"]; ok {
		t.Fatalf("ModelAliases retained provider-paired alias: %v", appCfg.ModelAliases)
	}
}

func TestModelAliasProviderStartupValidationAndWholeTargetReplacement(t *testing.T) {
	unmatched, err := parseFlags([]string{"--model-alias-provider", "fast=mock"})
	if err != nil {
		t.Fatal(err)
	}
	unmatchedCfg := appConfig(unmatched, nil, nil, nil, nil, nil)
	unmatchedCfg.Workspace, unmatchedCfg.UseMock, unmatchedCfg.NoSoul = t.TempDir(), true, true
	if built, err := app.Build(context.Background(), unmatchedCfg); err == nil {
		built.Close()
		t.Fatal("startup accepted unmatched --model-alias-provider")
	}

	replacement, err := parseFlags([]string{"--model-alias", "fast=cli-model"})
	if err != nil {
		t.Fatal(err)
	}
	target := appConfig(replacement, nil, nil, nil, nil, nil).ModelAliasTargets["fast"]
	if target.ProviderID != "" || target.Model != "cli-model" {
		t.Fatalf("CLI scalar target = %+v, want contextual cli-model with no inherited provider", target)
	}
}

func TestModelAliasEffortFlagAndValidation(t *testing.T) {
	cfg, err := parseFlags([]string{"--model-alias-effort", "fast=Low", "--model-alias", "fast=opaque/id"})
	if err != nil {
		t.Fatal(err)
	}
	appCfg := appConfig(cfg, nil, nil, nil, nil, nil)
	target, ok := appCfg.ModelAliasTargets["fast"]
	if !ok || target.ProviderID != "" || target.Model != "opaque/id" || target.Effort != "low" {
		t.Fatalf("ModelAliasTargets[fast] = %+v, %v; want opaque/id low", target, ok)
	}
	if _, ok := appCfg.ModelAliases["fast"]; ok {
		t.Fatalf("ModelAliases retained effort-bearing alias: %v", appCfg.ModelAliases)
	}

	for _, args := range [][]string{
		{"--model-alias-effort", "fast=low"},
		{"--model-alias", "fast=opaque/id", "--model-alias-effort", "fast=turbo"},
		{"--model-alias", "fast=opaque/id", "--model-alias-effort", "fast="},
	} {
		parsed, err := parseFlags(args)
		if err != nil {
			t.Fatalf("parseFlags(%v): %v", args, err)
		}
		badCfg := appConfig(parsed, nil, nil, nil, nil, nil)
		badCfg.Workspace, badCfg.UseMock, badCfg.NoSoul = t.TempDir(), true, true
		if built, err := app.Build(context.Background(), badCfg); err == nil {
			built.Close()
			t.Fatalf("startup accepted invalid --model-alias-effort args %v", args)
		}
	}
}
