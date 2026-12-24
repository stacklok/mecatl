package app

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestCustomProviderLiveModalitiesAreAuthoritative proves an OpenAI-compatible
// custom provider's explicit input modalities override the adapter-wide protocol
// capability, while omitted modality metadata keeps the established fallback.
func TestCustomProviderLiveModalitiesAreAuthoritative(t *testing.T) {
	for _, flavor := range []string{"openai-responses", "openai-chat-completions"} {
		t.Run(flavor, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":[
					{"id":"text-only","display_name":"Text only","input":["text"],"output":["text"]},
					{"id":"vision","display_name":"Vision","input":["text","image"],"output":["text"]},
					{"id":"unknown-modalities","display_name":"Unknown modalities"},
					{"id":"llama-text","object":"model","owned_by":"llamacpp","architecture":{"input_modalities":["text"],"output_modalities":["text"]}},
					{"id":"llama-multimodal","object":"model","owned_by":"llamacpp","architecture":{"input_modalities":["text","image","audio","video"],"output_modalities":["text"]}}
				]}`))
			}))
			defer server.Close()

			cfg := customProviderConfig()
			definition := cfg.ProviderDefinitions["gateway-responses"]
			definition.APIFlavor = flavor
			definition.BaseURL = server.URL + "/v1"
			cfg.ProviderDefinitions[definition.ID] = definition
			reg, err := buildProviderRegistry(cfg, fakeEnv(nil))
			if err != nil {
				t.Fatalf("buildProviderRegistry: %v", err)
			}

			models := discoverAllModels(t, reg)
			projected := make(map[string]bool, len(models))
			for _, m := range models {
				if m.ProviderId == definition.ID {
					projected[m.Id] = m.GetImage()
				}
			}
			audio := func(model string) bool { return modelCapability(reg, definition.ID, model).Audio }
			if projected["text-only"] {
				t.Error("text-only model advertised image input despite its explicit live declaration")
			}
			if !projected["vision"] {
				t.Error("vision model did not advertise its explicitly declared image input")
			}
			if !projected["unknown-modalities"] {
				t.Error("model without modality metadata lost the adapter-capability fallback")
			}
			if projected["llama-text"] || audio("llama-text") {
				t.Error("text-only architecture.input_modalities model advertised media input")
			}
			if !projected["llama-multimodal"] {
				t.Error("architecture.input_modalities model did not advertise its declared image input")
			}
			// Only the Chat Completions adapter can send audio.
			if wantAudio := flavor == "openai-chat-completions"; audio("llama-multimodal") != wantAudio {
				t.Errorf("llama-multimodal audio = %v, want %v", audio("llama-multimodal"), wantAudio)
			}
			if wantAudio := flavor == "openai-chat-completions"; audio("unknown-modalities") != wantAudio {
				t.Errorf("unknown-modalities audio = %v, want adapter fallback %v", audio("unknown-modalities"), wantAudio)
			}
		})
	}
}
