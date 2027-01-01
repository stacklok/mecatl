package cliconfig

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stacklok/mecatl/internal/adapter/permconfig"
	"github.com/stacklok/mecatl/internal/adapter/xdgconfig"
	"github.com/stacklok/mecatl/internal/app"
)

func chatGPTRootEnv(xdg, home string) xdgconfig.ResolveEnv {
	return xdgconfig.ResolveEnv{
		Getenv: func(key string) string {
			if key == "XDG_CONFIG_HOME" {
				return xdg
			}
			return ""
		},
		Environ:     func() []string { return nil },
		UserHomeDir: func() (string, error) { return home, nil },
		ReadFile:    func(string) ([]byte, error) { return nil, nil },
	}
}

func TestDefaultChatGPTRoot(t *testing.T) {
	abs := filepath.Join(string(filepath.Separator), "cfg")
	cases := []struct {
		name string
		env  xdgconfig.ResolveEnv
		want string
	}{
		{"absolute XDG", chatGPTRootEnv(abs, ""), filepath.Join(abs, "mecatl", "chatgpt")},
		{"unclean absolute XDG is cleaned", chatGPTRootEnv(abs+"/x/../", ""), filepath.Join(abs, "mecatl", "chatgpt")},
		{"absolute HOME fallback", chatGPTRootEnv("", abs), filepath.Join(abs, ".config", "mecatl", "chatgpt")},
		{"relative XDG", chatGPTRootEnv("rel", abs), ""},
		{"relative HOME without XDG", chatGPTRootEnv("", "relhome"), ""},
		{"no base", chatGPTRootEnv("", ""), ""},
		{"home error", xdgconfig.ResolveEnv{
			Getenv:      func(string) string { return "" },
			UserHomeDir: func() (string, error) { return abs, errors.New("no home") },
		}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DefaultChatGPTRoot(tc.env); got != tc.want {
				t.Fatalf("DefaultChatGPTRoot = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestChatGPTRootResolvedByBothSnapshotPaths(t *testing.T) {
	abs := filepath.Join(string(filepath.Separator), "cfg")
	want := filepath.Join(abs, "mecatl", "chatgpt")
	for name, env := range map[string]xdgconfig.ResolveEnv{"absolute": chatGPTRootEnv(abs, ""), "relative": chatGPTRootEnv("rel", "")} {
		wantRoot := want
		if name == "relative" {
			wantRoot = ""
		}
		t.Run(name, func(t *testing.T) {
			flagsKeys := (&ProviderFlags{}).resolve(env, time.Now())
			if flagsKeys.ChatGPTRoot != wantRoot {
				t.Fatalf("ProviderFlags.resolve ChatGPTRoot = %q, want %q", flagsKeys.ChatGPTRoot, wantRoot)
			}
			providers, err := ResolveProviderCredentials(nil, permconfig.ProviderDefinitions{}, env)
			if err != nil {
				t.Fatal(err)
			}
			if providers.ChatGPTRoot != wantRoot {
				t.Fatalf("ResolveProviders ChatGPTRoot = %q, want %q", providers.ChatGPTRoot, wantRoot)
			}
			if flagsKeys.Any() || providers.Any() {
				t.Fatal("a ChatGPT root path counted as a provider credential")
			}
		})
	}
}

func TestChatGPTRootIsNotEnrollmentProof(t *testing.T) {
	if (ResolvedCredentials{ChatGPTRoot: "/cfg/mecatl/chatgpt"}).Any() {
		t.Fatal("Any() treated ChatGPTRoot as proof of enrollment")
	}
	if slices.Contains(knownAuthProviders, "chatgpt") {
		t.Fatal("chatgpt must not be an auth.yaml provider")
	}
}

func TestApplyResolvedProjectsChatGPTRootOnlyForOAuthRoots(t *testing.T) {
	keys := ResolvedCredentials{OpenAI: "sk-test", ChatGPTRoot: "/cfg/mecatl/chatgpt"}
	var full app.Config
	(*ProviderFlags)(nil).ApplyResolved(&full, keys)
	if full.ChatGPTRoot != keys.ChatGPTRoot || full.OpenAIKey != "sk-test" {
		t.Fatalf("ApplyResolved = root %q key set %v", full.ChatGPTRoot, full.OpenAIKey != "")
	}
	var apiOnly app.Config
	(*ProviderFlags)(nil).ApplyResolvedAPIKeys(&apiOnly, keys)
	if apiOnly.ChatGPTRoot != "" || apiOnly.OpenAIKey != "sk-test" {
		t.Fatalf("ApplyResolvedAPIKeys = root %q key set %v", apiOnly.ChatGPTRoot, apiOnly.OpenAIKey != "")
	}
}
