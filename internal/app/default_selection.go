package app

import (
	"context"
	"fmt"
	"strings"
)

func lookupConfiguredAliasTarget(cfg Config, selector string) (ModelTarget, bool) {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return ModelTarget{}, false
	}
	if target, ok := cfg.ModelAliasTargets[selector]; ok {
		return target, true
	}
	if model, ok := cfg.ModelAliases[selector]; ok {
		return ModelTarget{Model: strings.TrimSpace(model)}, true
	}
	return ModelTarget{}, false
}

func applyDeploymentDefaultTarget(cfg Config) (Config, error) {
	// An explicit --model alias wins the effort and the provider; the --default-model
	// alias below still resolves to a concrete id so validation sees a real model.
	modelWins, modelProviderSet := false, false
	if modelSel := strings.TrimSpace(cfg.Model); modelSel != "" {
		modelWins = true
		// An explicit --default-provider is the operator's provider for --model too, so the
		// --default-model alias must not replace it.
		modelProviderSet = cfg.DefaultProviderFlagSet
		if target, ok := lookupConfiguredAliasTarget(cfg, modelSel); ok && strings.TrimSpace(target.Model) != "" {
			cfg.Model = strings.TrimSpace(target.Model)
			if target.ProviderID != "" && !cfg.DefaultProviderFlagSet {
				cfg.DefaultProvider = strings.TrimSpace(target.ProviderID)
				modelProviderSet = true
			}
			cfg.defaultAliasEffort = strings.TrimSpace(target.Effort)
		}
	}
	if cfg.defaultModelFromAlias {
		return cfg, nil // models.default already resolved its alias before registry construction.
	}
	selector := strings.TrimSpace(cfg.DefaultModel)
	if selector == "" {
		return cfg, nil
	}
	target, known := lookupModelAliasTarget(cfg, selector)
	if !known {
		return cfg, nil
	}
	if strings.TrimSpace(target.Model) == "" {
		return cfg, fmt.Errorf("default model %q means inherit", selector)
	}
	if target.ProviderID != "" {
		// A provider chosen by the --model alias stays; otherwise the --default-model
		// alias provider applies as before. The default model id always follows the alias.
		if !modelProviderSet {
			cfg.DefaultProvider = target.ProviderID
		}
		cfg.defaultModelFromAlias = true
	}
	if !modelWins && strings.TrimSpace(target.Effort) != "" {
		cfg.defaultAliasEffort = strings.TrimSpace(target.Effort)
	}
	cfg.DefaultModel = strings.TrimSpace(target.Model)
	return cfg, nil
}

// ResolveDeploymentDefault validates a persisted deployment default's provider with
// the same registry and default-model resolver used at startup, without contacting
// a provider. A supplied model is validated as an alias or concrete model selector,
// but not against an offline catalog: its availability is provider-runtime truth.
// It returns the concrete provider/model pair selected by startup.
func ResolveDeploymentDefault(ctx context.Context, cfg Config) (string, string, error) {
	cfg.DefaultProvider = strings.TrimSpace(cfg.DefaultProvider)
	cfg.DefaultModel = strings.TrimSpace(cfg.DefaultModel)
	var err error
	cfg, err = applyDeploymentDefaultTarget(cfg)
	if err != nil {
		return "", "", err
	}
	cfg.skipProviderNetworkDiscovery = true
	reg, err := buildProviderRegistryContext(ctx, cfg, cfg.envDetector)
	if err != nil {
		return "", "", err
	}
	defer reg.Close()
	if err := validateDefaultProvider(cfg, reg); err != nil {
		return "", "", err
	}
	model := reg.ResolvedDefaultModel()
	if model == "" {
		return "", "", fmt.Errorf("default provider %q has no offline-known default model; specify MODEL", reg.Default())
	}
	return reg.Default(), model, nil
}
