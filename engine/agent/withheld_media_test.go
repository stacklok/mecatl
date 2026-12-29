package agent_test

import (
	"context"
	"fmt"
	"iter"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
)

type contentRejectedError struct {
	typedFailureError
	rejected bool
}

func (e *contentRejectedError) ContentRejected() bool { return e.rejected }

func rejection(disposition session.RetryDisposition, progress session.StreamProgress, rejected bool) *contentRejectedError {
	return &contentRejectedError{typedFailureError: typedFailureError{disposition: disposition, progress: progress}, rejected: rejected}
}

const withheldImageNote = "[image: image/png, 2KB, omitted: the provider rejected it]"

func TestContentRejectionWithholdsMediaFromLaterRequests(t *testing.T) {
	rec := &requestRecorder{}
	llm := mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(rec.observe)},
		mockllm.ErrorTurn(rejection(session.RetryDispositionPermanent, session.StreamProgressPrecommit, true)),
		mockllm.TextTurn("hello"),
	)
	e := newEngine(agent.Deps{LLM: llm, Catalog: catalogWith(t, loopTool())})
	sess := newSession(t, session.Limits{})
	env := agent.EnvForWS(memfs.NewWorkspace("/ws"), nil)
	image := session.Content{Kind: session.MediaImage, MIMEType: "image/png", Data: make([]byte, 2048)}

	res := lastResult(t, drain(e.Run(context.Background(), sess, env, agent.RunRequest{Text: "describe", Parts: []session.Content{image}})))
	if res.Stop != session.StopError || !res.ContentRejected {
		t.Fatalf("result stop=%q content_rejected=%v, want error/true", res.Stop, res.ContentRejected)
	}
	if err := sess.Recover(); err != nil {
		t.Fatal(err)
	}
	if res := lastResult(t, drain(e.Run(context.Background(), sess, env, agent.RunRequest{Text: "hello"}))); res.Stop == session.StopError {
		t.Fatalf("follow-up failed: %s", res.Error)
	}

	if rec.count() != 2 {
		t.Fatalf("requests = %d, want 2", rec.count())
	}
	if !hasImage(rec.get(0).Messages) {
		t.Fatal("first request did not carry the image")
	}
	if hasImage(rec.get(1).Messages) {
		t.Fatal("follow-up request still carried the rejected image")
	}
	if !messagesContain(rec.get(1).Messages, withheldImageNote) {
		t.Fatalf("follow-up request lacks the placeholder %q", withheldImageNote)
	}
	saved := sess.Conversation.Messages
	if !hasImage(saved) {
		t.Fatal("saved conversation lost the image")
	}
	for _, m := range saved {
		if len(m.Parts) > 0 && !m.MediaWithheld {
			t.Fatal("saved image message is not marked withheld")
		}
	}
}

func TestOtherFailuresDoNotWithholdMedia(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  *contentRejectedError
	}{
		{"permanent but not a content rejection", rejection(session.RetryDispositionPermanent, session.StreamProgressPrecommit, false)},
		{"retryable", rejection(session.RetryDispositionRetryable, session.StreamProgressPrecommit, true)},
		{"after visible output", rejection(session.RetryDispositionPermanent, session.StreamProgressVisible, true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEngine(agent.Deps{LLM: mockllm.New(mockllm.ErrorTurn(tc.err)), Catalog: catalogWith(t, loopTool())})
			sess := newSession(t, session.Limits{})
			image := session.Content{Kind: session.MediaImage, MIMEType: "image/png", Data: make([]byte, 2048)}
			res := lastResult(t, drain(e.Run(context.Background(), sess, agent.EnvForWS(memfs.NewWorkspace("/ws"), nil), agent.RunRequest{Text: "describe", Parts: []session.Content{image}})))
			if res.ContentRejected {
				t.Error("result reported a content rejection")
			}
			for _, m := range sess.Conversation.Messages {
				if m.MediaWithheld {
					t.Fatal("media was withheld")
				}
			}
		})
	}
}

func TestContentRejectionWithholdsToolResultMedia(t *testing.T) {
	rec := &requestRecorder{}
	llm := mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(rec.observe)},
		mockllm.ToolCallTurn(session.ToolCall{ID: "shot", Name: "Screenshot", Args: []byte(`{}`)}),
		mockllm.ErrorTurn(rejection(session.RetryDispositionPermanent, session.StreamProgressPrecommit, true)),
		mockllm.TextTurn("hello"),
	)
	image := session.Content{BlockKind: session.BlockImage, Kind: session.MediaImage, MIMEType: "image/png", Data: make([]byte, 2048)}
	cat := catalogWith(t, &fakeTool{name: "Screenshot", readOnly: true, exec: func(context.Context, session.ToolCall, tool.Workspace) (session.ToolResult, error) {
		return session.NewToolResultWithParts("shot", "screenshot", []session.Content{image}), nil
	}})
	e := newEngine(agent.Deps{LLM: llm, Catalog: cat})
	sess := newSession(t, session.Limits{})
	env := agent.EnvForWS(memfs.NewWorkspace("/ws"), nil)

	if res := lastResult(t, drain(e.Run(context.Background(), sess, env, agent.RunRequest{Text: "take a screenshot"}))); !res.ContentRejected {
		t.Fatalf("result content_rejected=false, error %q", res.Error)
	}
	if err := sess.Recover(); err != nil {
		t.Fatal(err)
	}
	drain(e.Run(context.Background(), sess, env, agent.RunRequest{Text: "hello"}))

	if rec.count() != 3 {
		t.Fatalf("requests = %d, want 3", rec.count())
	}
	kept := false
	for _, m := range sess.Conversation.Messages {
		kept = kept || m.MediaWithheld && m.ToolResult != nil && len(m.ToolResult.Parts) == 1
	}
	if !kept {
		t.Fatal("saved conversation lost the tool-result image or its withheld mark")
	}
	for _, m := range rec.get(2).Messages {
		if m.ToolResult == nil || m.ToolResult.CallID != "shot" {
			continue
		}
		if len(m.ToolResult.Parts) != 0 {
			t.Fatal("follow-up request still carried the rejected tool-result image")
		}
		if !strings.Contains(m.ToolResult.Content, withheldImageNote) {
			t.Fatalf("tool result content = %q, want the placeholder", m.ToolResult.Content)
		}
		return
	}
	t.Fatal("follow-up request has no screenshot tool result")
}

// startFailProvider fails its first Stream call before streaming, as an adapter
// does when it can't encode a media part, then delegates.
type startFailProvider struct {
	err    error
	inner  port.LLMProvider
	failed bool
}

func (p *startFailProvider) Capabilities() port.ProviderCapabilities { return p.inner.Capabilities() }

func (p *startFailProvider) Stream(ctx context.Context, req port.LLMRequest) (iter.Seq2[port.Chunk, error], error) {
	if !p.failed {
		p.failed = true
		return nil, p.err
	}
	return p.inner.Stream(ctx, req)
}

func TestEncodingRefusalWithholdsMedia(t *testing.T) {
	rec := &requestRecorder{}
	llm := &startFailProvider{
		err:   fmt.Errorf("adapter: %w", rejection(session.RetryDispositionPermanent, session.StreamProgressUnknown, true)),
		inner: mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(rec.observe)}, mockllm.TextTurn("hello")),
	}
	e := newEngine(agent.Deps{LLM: llm, Catalog: catalogWith(t, loopTool())})
	sess := newSession(t, session.Limits{})
	env := agent.EnvForWS(memfs.NewWorkspace("/ws"), nil)
	image := session.Content{Kind: session.MediaImage, MIMEType: "image/png", Data: make([]byte, 2048)}

	if res := lastResult(t, drain(e.Run(context.Background(), sess, env, agent.RunRequest{Text: "describe", Parts: []session.Content{image}}))); !res.ContentRejected {
		t.Fatalf("result content_rejected=false, error %q", res.Error)
	}
	if err := sess.Recover(); err != nil {
		t.Fatal(err)
	}
	drain(e.Run(context.Background(), sess, env, agent.RunRequest{Text: "hello"}))
	if rec.count() != 1 || hasImage(rec.get(0).Messages) || !messagesContain(rec.get(0).Messages, withheldImageNote) {
		t.Fatalf("follow-up request did not withhold the image (%d requests)", rec.count())
	}
}

func hasImage(msgs []session.Message) bool {
	for _, m := range msgs {
		for _, p := range m.Parts {
			if p.Kind == session.MediaImage {
				return true
			}
		}
	}
	return false
}

func messagesContain(msgs []session.Message, s string) bool {
	for _, m := range msgs {
		if strings.Contains(m.Text, s) {
			return true
		}
	}
	return false
}
