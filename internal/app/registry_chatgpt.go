package app

import (
	"context"
	"fmt"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/internal/adapter/chatgpt"
	"github.com/stacklok/mecatl/provider/openai"
)

// newChatGPTStatusHints is the chatgpt provider_status remediation copy.
func newChatGPTStatusHints(cfg Config) map[string]string {
	h := newChatGPTLoginHints(cfg)
	return map[string]string{
		statusUnreachable:  "check connectivity to api.openai.com and retry",
		statusUnauthorized: h.runCmd + " to sign in again or enable ChatGPT plan usage",
		statusEmpty:        "check the subscription or " + h.runCmd,
	}
}

// newChatGPTCompatOptions applies chatgpt error remediation on every mint and keeps
// prompt_cache_breakpoint off until the endpoint is verified to accept it.
func newChatGPTCompatOptions(cfg Config) openAICompatOptions {
	return openAICompatOptions{remediate: wrapChatGPTRemediation(newChatGPTLoginHints(cfg)), disablePromptCacheBreakpoints: true}
}

// ChatGPTAvailable reports whether cfg.ChatGPTRoot holds a saved chatgpt
// registration. It reads only registrations.json: never the credential store,
// the OS keyring, or D-Bus. An empty root is never derived from a default.
func ChatGPTAvailable(cfg Config) bool {
	if cfg.ChatGPTRoot == "" {
		return false
	}
	ok, err := chatgpt.HasRegistration(cfg.ChatGPTRoot)
	return err == nil && ok
}

// newChatGPTEntry registers chatgpt when cfg.ChatGPTRoot holds a saved
// registration. Startup inspection is filesystem-only; the TokenSource reloads
// state per request, so a later external login or logout takes effect without
// a restart. A signed-out or plan-usage-disabled registration stays registered
// but is excluded from automatic default selection. The returned closer
// releases the TokenSource's cached store handle and belongs to the registry.
//
// Deliberately not routed through providerKey/providerEnvVars: a ChatGPT
// subscription and an OpenAI API key are separate billing identities, so
// OPENAI_API_KEY never enables or authenticates this entry.
func newChatGPTEntry(cfg Config) (providerEntry, func(), error) {
	if cfg.ChatGPTRoot == "" {
		return providerEntry{}, nil, nil
	}
	ok, err := chatgpt.HasRegistration(cfg.ChatGPTRoot)
	if err != nil {
		return providerEntry{}, nil, fmt.Errorf("chatgpt: inspect registration: %w", err)
	}
	if !ok {
		return providerEntry{}, nil, nil
	}
	status, err := chatgpt.InspectStatus(cfg.ChatGPTRoot)
	if err != nil {
		return providerEntry{}, nil, fmt.Errorf("chatgpt: inspect registration: %w", err)
	}
	diag := cfg.diag()
	source, err := chatgpt.NewTokenSource(chatgpt.TokenSourceOptions{
		Root:      cfg.ChatGPTRoot,
		Transport: cfg.chatGPTTransport,
		Keyring:   cfg.chatGPTKeyring,
		Now:       cfg.chatGPTNow,
		OnWarning: func(kind chatgpt.WarningKind) {
			diag.Log(context.Background(), port.LevelWarn, "chatgpt token refresh warning", "provider", providerChatGPT, "kind", string(kind))
		},
	})
	if err != nil {
		return providerEntry{}, nil, fmt.Errorf("chatgpt: %w", err)
	}
	closer := func() { _ = source.Close() }
	policy, err := chatgpt.NewRequestPolicy(source, cfg.chatGPTTransport)
	if err != nil {
		closer()
		return providerEntry{}, nil, fmt.Errorf("chatgpt: %w", err)
	}
	hints := newChatGPTLoginHints(cfg)
	entry := newOpenAICompatEntryWith(cfg, providerChatGPT, "policy-owned", chatgpt.APIBaseURL, newChatGPTCompatOptions(cfg),
		openai.WithHTTPClient(policy.HTTPClientWithFinalTransport(withSessionCorrelationTransport)))
	entry.lister = chatGPTLister{inner: chatgpt.NewLister(policy)}
	entry.entitledInventory = true
	entry.statusHints = newChatGPTStatusHints(cfg)
	switch status.State {
	case chatgpt.StateActive:
	case chatgpt.StatePlanUsageDisabled:
		entry.excludeFromAutoDefault = true
		entry.excludeReason = chatGPTAuthGuidance(chatgpt.ErrorPlanUsageDisabled, hints)
	default:
		entry.excludeFromAutoDefault = true
		entry.excludeReason = chatGPTAuthGuidance(chatgpt.ErrorSignedOut, hints)
	}
	return entry, closer, nil
}
