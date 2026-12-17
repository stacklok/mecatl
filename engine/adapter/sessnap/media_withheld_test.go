package sessnap

import (
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/session"
)

func TestMediaWithheldRoundTrip(t *testing.T) {
	newSession := func() *session.Session {
		s := session.New("withheld", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "v1"}, session.Limits{}, time.Unix(0, 0))
		if err := s.RecordUserPromptWithParts("look", []session.Content{{Kind: session.MediaImage, MIMEType: "image/png", Data: []byte("png")}}, nil); err != nil {
			t.Fatal(err)
		}
		return s
	}

	plain, err := Marshal(newSession())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain), "media_withheld") {
		t.Fatal("a snapshot with nothing withheld wrote media_withheld")
	}

	s := newSession()
	if err := s.BeginTurn(); err != nil {
		t.Fatal(err)
	}
	if err := s.Fail(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WithholdRejectedMedia(); err != nil {
		t.Fatal(err)
	}
	wire, err := Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Unmarshal(wire)
	if err != nil {
		t.Fatal(err)
	}
	m := got.Conversation.Messages[0]
	if !m.MediaWithheld || len(m.Parts) != 1 {
		t.Fatalf("restored message withheld=%v parts=%d, want true/1", m.MediaWithheld, len(m.Parts))
	}
}
