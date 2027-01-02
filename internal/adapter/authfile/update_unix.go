package authfile

import (
	"context"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/stacklok/mecatl/internal/adapter/privatefile"
	"github.com/stacklok/mecatl/internal/adapter/providerid"
	"github.com/stacklok/mecatl/internal/adapter/xdgconfig"
)

var errConfigDirUnavailable = errors.New("mecatl config directory is unavailable")

func updateSupported() bool { return privatefile.Supported() }

// conventionalTarget returns the one auth.yaml path whose missing parent
// directories an update may create, and whether several levels may be missing
// (an env.ConfigDir override). It fails closed when no config directory resolves.
func conventionalTarget(env xdgconfig.ResolveEnv) (string, bool, error) {
	path := DefaultPath(env)
	if path == "" {
		return "", false, errConfigDirUnavailable
	}
	return path, env.ConfigDir != "", nil
}

func preflightAPIKeyUpdateTarget(path string) error {
	conventional, _, err := conventionalTarget(xdgconfig.OSEnv)
	if err != nil {
		return err
	}
	return privatefile.Preflight(path, conventional, maxFileBytes, validateAuthDocument)
}

func updateAPIKey(ctx context.Context, env xdgconfig.ResolveEnv, path string, update APIKeyUpdate) (CommitState, error) {
	operation := "set"
	if update.APIKey == nil {
		operation = "remove"
	}
	if !providerid.Valid(update.Provider) {
		return CommitNotApplied, errors.New("auth update for provider: invalid provider id")
	}
	switch update.Provider {
	case "mock", "openai-codex", "chatgpt", "toolhive":
		return CommitNotApplied, fmt.Errorf("auth %s for provider %s: provider does not use API keys", operation, update.Provider)
	}
	if update.APIKey != nil && !utf8.ValidString(*update.APIKey) {
		return CommitNotApplied, fmt.Errorf("auth %s for provider %s: API key is not valid UTF-8", operation, update.Provider)
	}
	conventional, nested, err := conventionalTarget(env)
	if err != nil {
		return CommitNotApplied, fmt.Errorf("auth %s for provider %s: %w", operation, update.Provider, err)
	}
	mutate := func(data []byte) ([]byte, bool, error) {
		return mutateAuth(data, update)
	}
	var state CommitState
	if nested {
		state, err = privatefile.UpdateNested(ctx, path, conventional, maxFileBytes, mutate)
	} else {
		state, err = privatefile.Update(ctx, path, conventional, maxFileBytes, mutate)
	}
	if err != nil {
		if errors.Is(err, privatefile.ErrConfigurationChanged) {
			return state, errConfigurationChanged
		}
		return state, fmt.Errorf("auth %s for provider %s: %w", operation, update.Provider, err)
	}
	return state, nil
}
