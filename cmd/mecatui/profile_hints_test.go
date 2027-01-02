package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/internal/adapter/authfile"
	"github.com/stacklok/mecatl/internal/adapter/llmendpoint"
	"github.com/stacklok/mecatl/internal/adapter/permconfig"
	"github.com/stacklok/mecatl/internal/cliconfig"
)

func TestProviderCommandsProfileAwareHints(t *testing.T) {
	e := newProfileWiringEnv(t)
	def := mustProfilePaths(t, profileSelection{})
	work := mustProfilePaths(t, profileSelection{Profile: "work", ProfileSet: true})
	customRoot := filepath.Join(e.root, "custom dir")
	custom := mustProfilePaths(t, profileSelection{
		ConfigDir: filepath.Join(customRoot, "config"), ConfigDirSet: true,
		StateDir: filepath.Join(customRoot, "state"), StateDirSet: true,
		DataDir: filepath.Join(customRoot, "data"), DataDirSet: true,
	})

	if got := def.ProvidersCommand(""); got != "mecatui providers" {
		t.Fatalf("default empty subcommand = %q", got)
	}
	if got := def.ProvidersCommand("status"); got != "mecatui providers status" {
		t.Fatalf("default status = %q", got)
	}
	if got := work.ProvidersCommand(""); got != "mecatui --profile work providers" {
		t.Fatalf("named empty subcommand = %q", got)
	}
	if got := work.ProvidersCommand("login corp"); got != "mecatui --profile work providers login corp" {
		t.Fatalf("named login = %q", got)
	}
	if got, want := custom.ProvidersCommand("setup"), "mecatui "+custom.SelectorHint()+" providers setup"; got != want {
		t.Fatalf("custom setup = %q, want %q", got, want)
	}
	if got := def.LoginCommand(""); got != "mecatui login" {
		t.Fatalf("default empty login = %q", got)
	}
	if got := def.LoginCommand("gw.example:443"); got != "mecatui login gw.example:443" {
		t.Fatalf("default target login = %q", got)
	}
	if got := work.LoginCommand(""); got != "mecatui --profile work login" {
		t.Fatalf("named empty login = %q", got)
	}
	if got := work.LoginCommand("ADDRESS"); got != "mecatui --profile work login ADDRESS" {
		t.Fatalf("named target login = %q", got)
	}
	if got, want := custom.LoginCommand("gw.example:443"), "mecatui "+custom.SelectorHint()+" login gw.example:443"; got != want {
		t.Fatalf("custom login = %q, want %q", got, want)
	}

	assertProfileScoped := func(t *testing.T, text string, wants ...string) {
		t.Helper()
		for _, want := range wants {
			if !strings.Contains(text, want) {
				t.Errorf("output %q missing %q", text, want)
			}
		}
		if strings.Contains(text, "mecatui providers") {
			t.Errorf("output %q contains bare default-profile hint `mecatui providers`", text)
		}
	}

	t.Run("status empty and unknown provider", func(t *testing.T) {
		cmds := providerCommands{
			paths: work,
			backend: providerBackend{
				inspect:           func() (providerInspection, error) { return providerInspection{}, nil },
				toolHiveAvailable: func() bool { return false },
				chatGPTInspect:    chatGPTNotEnrolled,
			},
		}
		var out bytes.Buffer
		if err := cmds.runStatus(t.Context(), invocationResolution{mode: modeProviderStatus}, &out, io.Discard); err != nil {
			t.Fatalf("runStatus empty: %v", err)
		}
		assertProfileScoped(t, out.String(),
			"`mecatui --profile work providers setup`",
			"`mecatui --profile work providers add PROVIDER`",
		)
		err := cmds.runStatus(t.Context(), invocationResolution{mode: modeProviderStatus, providerName: "missing"}, io.Discard, io.Discard)
		if err == nil {
			t.Fatal("expected unknown provider error")
		}
		assertProfileScoped(t, err.Error(), "`mecatui --profile work providers`")
	})

	t.Run("status next steps across provider classes", func(t *testing.T) {
		oidcNotEnrolled := permconfig.ProviderDefinition{ID: "corp-oidc", APIFlavor: "openai-chat-completions", BaseURL: "https://oidc.example/v1", Auth: permconfig.ProviderAuth{Method: providerAuthOIDC}}
		oidcExpired := permconfig.ProviderDefinition{ID: "corp-exp", APIFlavor: "openai-chat-completions", BaseURL: "https://exp.example/v1", Auth: permconfig.ProviderAuth{Method: providerAuthOIDC}}
		cmds := providerCommands{
			paths: work,
			backend: providerBackend{
				toolHiveAvailable: func() bool { return false },
				chatGPTInspect:    chatGPTNotEnrolled,
				inspect: func() (providerInspection, error) {
					return providerInspection{
						credentials:      cliconfig.ResolvedCredentials{OpenAI: "sk-work"},
						selectedProvider: "removed-default",
						definitions: permconfig.ProviderDefinitions{
							"corp-ready": {ID: "corp-ready", APIFlavor: "openai-chat-completions", BaseURL: "https://ready.example/v1", Auth: permconfig.ProviderAuth{Method: providerAuthNone}},
							"corp-key":   {ID: "corp-key", APIFlavor: "openai-chat-completions", BaseURL: "https://key.example/v1", Auth: permconfig.ProviderAuth{Method: providerAuthAPIKey}},
							"corp-oidc":  oidcNotEnrolled,
							"corp-exp":   oidcExpired,
						},
					}, nil
				},
				openOIDCRuntime: func(_ context.Context, def permconfig.ProviderDefinition, _ bool, _ io.Writer) (nativeEndpointRuntime, error) {
					if def.ID == "corp-exp" {
						return profileHintOIDCRuntime{status: llmendpoint.StatusExpired}, nil
					}
					return profileHintOIDCRuntime{status: llmendpoint.StatusNotEnrolled}, nil
				},
			},
		}
		var out bytes.Buffer
		if err := cmds.runStatus(t.Context(), invocationResolution{mode: modeProviderStatus}, &out, io.Discard); err != nil {
			t.Fatalf("runStatus: %v", err)
		}
		assertProfileScoped(t, out.String(),
			"`mecatui --profile work providers set-default PROVIDER MODEL`",
			"`mecatui --profile work providers set-default corp-ready`",
			"`mecatui --profile work providers login corp-key`",
			"`mecatui --profile work providers login corp-oidc`",
			"`mecatui --profile work providers login corp-exp`",
		)
	})

	t.Run("add duplicate and no-login hints", func(t *testing.T) {
		dup := providerCommands{
			paths: work,
			backend: providerBackend{
				inspect: func() (providerInspection, error) {
					return providerInspection{definitions: permconfig.ProviderDefinitions{"corp": {ID: "corp"}}}, nil
				},
			},
		}
		err := dup.runAdd(t.Context(), invocationResolution{mode: modeProviderAdd, providerAction: providerActionAdd, providerName: "corp"}, io.Discard, io.Discard)
		if err == nil {
			t.Fatal("expected duplicate provider error")
		}
		assertProfileScoped(t, err.Error(), "`mecatui --profile work providers login corp`")

		add := providerCommands{
			paths: work,
			terminal: providerTerminal{
				readField: providerInput(t, "https://corp.example/v1", "1", "gpt-5", "1"),
			},
			backend: providerBackend{
				settingsPath: work.SettingsPath,
				inspect:      func() (providerInspection, error) { return providerInspection{}, nil },
				updateProviderMap: func(context.Context, string, permconfig.ProviderMapUpdate) (authfile.CommitState, error) {
					return authfile.CommitDurable, nil
				},
			},
		}
		var out bytes.Buffer
		err = add.runAdd(t.Context(), invocationResolution{
			mode: modeProviderAdd, providerAction: providerActionAdd, providerName: "corp", remaining: []string{"--no-login"},
		}, &out, io.Discard)
		if err != nil {
			t.Fatalf("runAdd --no-login: %v", err)
		}
		assertProfileScoped(t, out.String(), "Next login command: mecatui --profile work providers login corp\n")
	})

	t.Run("credential set-default and setup recovery hints", func(t *testing.T) {
		cmds := providerCommands{
			paths: work,
			terminal: providerTerminal{
				readAPIKey: func(context.Context, string) (string, error) { return "sk-test", nil },
				readField:  func(context.Context, string) (string, error) { return "y", nil },
			},
			backend: providerBackend{
				settingsPath: work.SettingsPath,
				loadCredentials: func() (providerCredentialConfig, error) {
					return providerCredentialConfig{authPath: work.AuthPath()}, nil
				},
				updateAPIKey: func(context.Context, string, authfile.APIKeyUpdate) (authfile.CommitState, error) {
					return authfile.CommitReplacementAppliedDurabilityUnknown, errors.New("sync failed")
				},
				resolveDefault: func(context.Context, string, string) (string, string, error) {
					return "openai", "gpt-5", nil
				},
				updateDefaults: func(context.Context, string, permconfig.DefaultUpdate) (authfile.CommitState, error) {
					return authfile.CommitReplacementAppliedDurabilityUnknown, errors.New("sync failed")
				},
				openOIDCRuntime: func(context.Context, permconfig.ProviderDefinition, bool, io.Writer) (nativeEndpointRuntime, error) {
					return profileHintOIDCRuntime{loginErr: context.Canceled, logoutErr: context.Canceled}, nil
				},
				inspect: func() (providerInspection, error) { return providerInspection{}, nil },
				updateProviderMap: func(context.Context, string, permconfig.ProviderMapUpdate) (authfile.CommitState, error) {
					return authfile.CommitDurable, nil
				},
			},
		}

		err := cmds.runAPIKey(t.Context(), invocationResolution{providerAction: providerActionLogin, providerName: "openai"}, work.AuthPath(), io.Discard, io.Discard)
		assertProfileScoped(t, err.Error(), "`mecatui --profile work providers status openai`")

		var stderr bytes.Buffer
		oidcDef := permconfig.ProviderDefinition{ID: "corp", Auth: permconfig.ProviderAuth{Method: providerAuthOIDC}}
		_ = cmds.runOIDC(t.Context(), invocationResolution{providerAction: providerActionLogin, providerName: "corp"}, oidcDef, io.Discard, &stderr)
		assertProfileScoped(t, stderr.String(), "`mecatui --profile work providers status`")
		stderr.Reset()
		_ = cmds.runOIDC(t.Context(), invocationResolution{providerAction: providerActionLogout, providerName: "corp"}, oidcDef, io.Discard, &stderr)
		assertProfileScoped(t, stderr.String(), "`mecatui --profile work providers status`")

		assertProfileScoped(t, cmds.oidcLifecycleError(providerActionLogin, "corp", llmendpoint.ErrNotEnrolled).Error(), "`mecatui --profile work providers login corp`")
		assertProfileScoped(t, cmds.oidcLifecycleError(providerActionLogout, "corp", llmendpoint.ErrNotEnrolled).Error(), "`mecatui --profile work providers status corp`")
		assertProfileScoped(t, cmds.oidcLifecycleError(providerActionLogin, "corp", errors.New("boom")).Error(), "`mecatui --profile work providers status corp`")

		err = cmds.runSetDefault(t.Context(), invocationResolution{mode: modeProviderSetDefault, providerName: "openai"}, io.Discard, io.Discard)
		assertProfileScoped(t, err.Error(), "`mecatui --profile work providers status`")

		cmds.terminal.readField = providerInput(t, "https://corp.example/v1", "1", "gpt-5", "3")
		err = cmds.setupCustomProvider(t.Context(), "corp", io.Discard, io.Discard)
		if err == nil {
			t.Fatal("expected disappeared provider definition error")
		}
		assertProfileScoped(t, err.Error(), "`mecatui --profile work providers status`")
	})

	e.assertPoisonUntouched(t)
}

type profileHintOIDCRuntime struct {
	status    llmendpoint.Status
	loginErr  error
	logoutErr error
}

func (r profileHintOIDCRuntime) Login(context.Context) error               { return r.loginErr }
func (r profileHintOIDCRuntime) Status(context.Context) llmendpoint.Status { return r.status }
func (r profileHintOIDCRuntime) Logout(context.Context) error              { return r.logoutErr }
func (profileHintOIDCRuntime) Close() error                                { return nil }
