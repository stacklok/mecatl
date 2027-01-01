package permconfig

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/stacklok/mecatl/internal/adapter/privatefile"
	"github.com/stacklok/mecatl/internal/adapter/xdgconfig"
)

var errConfigDirUnavailable = errors.New("mecatl config directory is unavailable")

// settingsTarget returns the one settings.yaml path whose missing parent
// directories an update may create, and whether several levels may be missing
// (an env.ConfigDir override). It fails closed when no config directory resolves.
func settingsTarget(env xdgconfig.ResolveEnv) (string, bool, error) {
	dir := xdgconfig.MecatlConfigDir(env)
	if dir == "" {
		return "", false, errConfigDirUnavailable
	}
	return filepath.Join(dir, SettingsFileName), env.ConfigDir != "", nil
}

func updateSettings(ctx context.Context, env xdgconfig.ResolveEnv, path string, mutate privatefile.Mutate) (privatefile.CommitState, error) {
	conventional, nested, err := settingsTarget(env)
	if err != nil {
		return privatefile.CommitNotApplied, err
	}
	if nested {
		return privatefile.UpdateNested(ctx, path, conventional, maxConfigBytes, mutate)
	}
	return privatefile.Update(ctx, path, conventional, maxConfigBytes, mutate)
}

func preflightDefaultsUpdateTarget(path string) error {
	conventional, _, err := settingsTarget(xdgconfig.OSEnv)
	if err != nil {
		return err
	}
	return privatefile.Preflight(path, conventional, maxConfigBytes, func(data []byte) error {
		_, _, err := mutateDefaults(data, DefaultUpdate{Provider: "openai", Model: "preflight"})
		return err
	})
}

// UpdateDefaults preserves the settings AST while changing only
// models.default_provider and models.default.
func UpdateDefaults(ctx context.Context, path string, update DefaultUpdate) (privatefile.CommitState, error) {
	return UpdateDefaultsWithEnv(ctx, xdgconfig.OSEnv, path, update)
}

// UpdateDefaultsWithEnv is UpdateDefaults resolving the conventional settings.yaml
// against env; a profile's env.ConfigDir may be created (see
// privatefile.UpdateNested, xdgconfig.MecatlConfigDir).
func UpdateDefaultsWithEnv(ctx context.Context, env xdgconfig.ResolveEnv, path string, update DefaultUpdate) (privatefile.CommitState, error) {
	if !providerIDPattern.MatchString(update.Provider) || strings.TrimSpace(update.Model) == "" {
		return privatefile.CommitNotApplied, errors.New("settings default update: invalid provider or model")
	}
	state, err := updateSettings(ctx, env, path, func(data []byte) ([]byte, bool, error) {
		return mutateDefaults(data, update)
	})
	if err != nil {
		if errors.Is(err, privatefile.ErrConfigurationChanged) {
			return state, err
		}
		return state, fmt.Errorf("settings default update: %w", err)
	}
	return state, nil
}
