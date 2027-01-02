package main

import (
	"bufio"
	"context"
	"io"
	"os"

	"github.com/stacklok/mecatl/internal/adapter/authfile"
	"github.com/stacklok/mecatl/internal/adapter/chatgpt"
	"github.com/stacklok/mecatl/internal/adapter/credentialstore"
	"github.com/stacklok/mecatl/internal/adapter/permconfig"
	"github.com/stacklok/mecatl/internal/adapter/toolhivellm"
)

// providerTerminal is the interactive input boundary for provider commands.
type providerTerminal struct {
	readField   func(context.Context, string) (string, error)
	readAPIKey  func(context.Context, string) (string, error)
	readRemoval func(context.Context, string) (bool, error)
}

// providerBackend groups all non-terminal external effects used by provider
// commands: configuration inspection and mutation, plus credential and lifecycle
// integration. Pure parsing and status presentation stay outside it.
type providerBackend struct {
	settingsPath      func() string
	inspect           func() (providerInspection, error)
	loadCredentials   func() (providerCredentialConfig, error)
	updateProviderMap func(context.Context, string, permconfig.ProviderMapUpdate) (authfile.CommitState, error)
	updateAPIKey      func(context.Context, string, authfile.APIKeyUpdate) (authfile.CommitState, error)
	updateDefaults    func(context.Context, string, permconfig.DefaultUpdate) (authfile.CommitState, error)
	openOIDCRuntime   func(context.Context, permconfig.ProviderDefinition, bool, io.Writer) (nativeEndpointRuntime, error)
	prepareOIDCRoot   func(string) error
	toolHiveAvailable func() bool
	toolHiveLogin     func(context.Context, bool) error
	resolveDefault    func(context.Context, string, string) (string, string, error)
	chatGPTLogin      func(context.Context, chatgpt.LoginOptions) (chatgpt.LoginResult, error)
	chatGPTLogout     func(context.Context, chatgpt.LogoutOptions) (chatgpt.LogoutResult, error)
	// chatGPTInspect is passive; see chatgpt.InspectStatus.
	chatGPTInspect func(string) (chatgpt.Status, error)
}

// providerCommands owns one invocation's terminal and provider backend dependencies.
// Tests customize a value instead of mutating process-wide package state.
type providerCommands struct {
	terminal                    providerTerminal
	backend                     providerBackend
	paths                       profilePaths // the selected profile's locations
	deferCredentialCancellation bool         // add must establish rollback before claiming no changes
}

var executeToolHiveLogin = func(ctx context.Context, skipBrowser bool) error {
	return toolhivellm.RunInteractiveLogin(ctx, "", skipBrowser, nil)
}

// newProviderCommands binds every provider read and write to paths, the selected
// profile. Writers may create a missing profile config directory; inspection
// never does.
func newProviderCommands(paths profilePaths) providerCommands {
	input := bufio.NewReader(os.Stdin)
	env := paths.ResolveEnv()
	return providerCommands{
		paths: paths,
		terminal: providerTerminal{
			readField: func(ctx context.Context, prompt string) (string, error) {
				return readProviderField(ctx, input, prompt)
			},
			readAPIKey:  readHiddenProviderAPIKey,
			readRemoval: readProviderRemovalConfirmationFromTerminal,
		},
		backend: providerBackend{
			settingsPath:    paths.SettingsPath,
			inspect:         func() (providerInspection, error) { return inspectLocalProviders(paths) },
			loadCredentials: func() (providerCredentialConfig, error) { return currentProviderCredentialConfig(paths) },
			updateProviderMap: func(ctx context.Context, path string, update permconfig.ProviderMapUpdate) (authfile.CommitState, error) {
				return permconfig.UpdateProviderMapWithEnv(ctx, env, path, update)
			},
			updateAPIKey: func(ctx context.Context, path string, update authfile.APIKeyUpdate) (authfile.CommitState, error) {
				return authfile.UpdateAPIKeyWithEnv(ctx, env, path, update)
			},
			updateDefaults: func(ctx context.Context, path string, update permconfig.DefaultUpdate) (authfile.CommitState, error) {
				return permconfig.UpdateDefaultsWithEnv(ctx, env, path, update)
			},
			openOIDCRuntime: func(ctx context.Context, definition permconfig.ProviderDefinition, noBrowser bool, urlWriter io.Writer) (nativeEndpointRuntime, error) {
				return openNativeEndpointRuntime(ctx, definition, noBrowser, urlWriter)
			},
			prepareOIDCRoot:   credentialstore.EnsurePrivateRoot,
			toolHiveAvailable: currentToolHiveAvailable,
			toolHiveLogin:     executeToolHiveLogin,
			resolveDefault: func(ctx context.Context, provider, model string) (string, string, error) {
				return resolveProviderDefaultWithContext(ctx, paths, provider, model)
			},
			chatGPTLogin:   chatgpt.Login,
			chatGPTLogout:  chatgpt.Logout,
			chatGPTInspect: chatgpt.InspectStatus,
		},
	}
}
