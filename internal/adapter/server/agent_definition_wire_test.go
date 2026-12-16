package server_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

func TestAgentDefinitionHTTPCreateRemainsStrict(t *testing.T) {
	svc := compatibilityInfoService(t, "", mockllm.New().Capabilities())
	t.Cleanup(svc.Close)
	for _, body := range []string{
		`{"agentDefinitionName":"reviewer"}`,
		`{"agent_definition_name":"reviewer","unknown":true}`,
		`{"agent_definition_name":"reviewer","agent_definition_name":"other"}`,
	} {
		rec := httptest.NewRecorder()
		server.NewHTTPHandler(svc).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/sessions", bytes.NewBufferString(body)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("create %s status = %d, want 400", body, rec.Code)
		}
	}
}
