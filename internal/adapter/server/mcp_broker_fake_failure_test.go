package server_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/server/servertest"
	brokercontract "github.com/stacklok/mecatl/internal/mcpbroker"
)

func TestMCPBrokerFakeAttachFailureFailsTheCreateBeforeAnythingIsCommitted(t *testing.T) {
	attachErr := errors.New("broker unreachable")
	broker := &servertest.MCPBroker{AttachErr: attachErr}
	store := memstore.New()
	svc := newFakeBrokerService(t, broker, store)

	if _, err := svc.CreateSession(t.Context(), session.ModeDefault, session.Limits{}); !errors.Is(err, attachErr) {
		t.Fatalf("CreateSession = %v, want it to wrap the attach error", err)
	}
	if want := []string{"attach fake-broker-session"}; !slices.Equal(broker.Events(), want) {
		t.Fatalf("broker calls = %v, want %v", broker.Events(), want)
	}
	if _, err := store.Load(t.Context(), "fake-broker-session"); err == nil {
		t.Fatal("a session was persisted although the broker attach failed")
	}
}

func TestMCPBrokerFakeCommitFailureAbortsTheAttachment(t *testing.T) {
	commitErr := errors.New("commit refused")
	broker := &servertest.MCPBroker{CommitErr: commitErr}
	store := memstore.New()
	svc := newFakeBrokerService(t, broker, store)

	if _, err := svc.CreateSession(t.Context(), session.ModeDefault, session.Limits{}); err == nil {
		t.Fatal("CreateSession succeeded although the broker commit failed")
	}
	want := []string{"attach fake-broker-session", "commit fake-broker-session", "abort fake-broker-session"}
	if !slices.Equal(broker.Events(), want) {
		t.Fatalf("broker calls = %v, want %v", broker.Events(), want)
	}
	// The abort ended the private creation: the next attach creates the logical session again.
	broker.CommitErr = nil
	if _, outcome, err := broker.AttachSession(t.Context(), "fake-broker-session"); err != nil || outcome != brokercontract.AttachCreated {
		t.Fatalf("attach after the abort = %v, %v; want a fresh creation", outcome, err)
	}
}

// The durable record goes first and broker cleanup after it is best-effort (I-8),
// so a broker that cannot delete leaves the delete a success.
func TestMCPBrokerFakeDeleteFailureAfterTheRecordIsGoneStillSucceeds(t *testing.T) {
	broker := &servertest.MCPBroker{}
	store := memstore.New()
	svc := newFakeBrokerService(t, broker, store)
	created, err := svc.CreateSession(t.Context(), session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	broker.DeleteErr = errors.New("broker delete failed")
	if err := svc.DeleteSession(t.Context(), created.ID); err != nil {
		t.Fatalf("DeleteSession = %v, want success: the broker cleanup is best-effort", err)
	}
	if _, err := store.Load(t.Context(), created.ID); err == nil {
		t.Fatal("the session record survived DeleteSession")
	}
	if !slices.Contains(broker.Events(), "delete fake-broker-session") {
		t.Fatalf("the Service never asked the broker to delete: %v", broker.Events())
	}
}
