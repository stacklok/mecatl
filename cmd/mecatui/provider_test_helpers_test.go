package main

import (
	"context"
	"errors"
	"testing"

	"github.com/stacklok/mecatl/internal/adapter/authfile"
	"github.com/stacklok/mecatl/internal/adapter/chatgpt"
	"github.com/stacklok/mecatl/internal/adapter/permconfig"
)

func testProviderCommands() providerCommands {
	commands := newProviderCommands(defaultOSProfilePaths())
	commands.backend.prepareOIDCRoot = nil
	commands.backend.toolHiveAvailable = func() bool { return false }
	commands.backend.inspect = providerInspectionLoader(providerInspection{})
	commands.backend.chatGPTInspect = chatGPTNotEnrolled
	commands.backend.chatGPTLogin = func(context.Context, chatgpt.LoginOptions) (chatgpt.LoginResult, error) {
		return chatgpt.LoginResult{}, errors.New("unexpected ChatGPT login")
	}
	commands.backend.chatGPTLogout = func(context.Context, chatgpt.LogoutOptions) (chatgpt.LogoutResult, error) {
		return chatgpt.LogoutResult{}, errors.New("unexpected ChatGPT logout")
	}
	return commands
}

// chatGPTNotEnrolled is a passive ChatGPT inspection that never reads the host.
func chatGPTNotEnrolled(string) (chatgpt.Status, error) {
	return chatgpt.Status{State: chatgpt.StateNotEnrolled}, nil
}

func providerInput(t *testing.T, values ...string) func(context.Context, string) (string, error) {
	t.Helper()
	return func(context.Context, string) (string, error) {
		if len(values) == 0 {
			t.Fatal("unexpected provider prompt")
		}
		value := values[0]
		values = values[1:]
		return value, nil
	}
}

func providerMapWriter(path string, writer func(context.Context, string, permconfig.ProviderMapUpdate) (authfile.CommitState, error)) providerBackend {
	backend := testProviderCommands().backend
	backend.settingsPath = func() string { return path }
	backend.updateProviderMap = writer
	return backend
}

func providerCredentialConfigLoader(cfg providerCredentialConfig) func() (providerCredentialConfig, error) {
	return func() (providerCredentialConfig, error) { return cfg, nil }
}

func providerInspectionLoader(inspection providerInspection) func() (providerInspection, error) {
	return func() (providerInspection, error) { return inspection, nil }
}

// testClientAuthRoot is the default profile's clientauth directory for the
// current (possibly xdg.Reload-ed) adrg/xdg config home.
func testClientAuthRoot() string {
	return defaultOSProfilePaths().ClientAuthDir()
}
