//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package chatgpt

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func newTestLister(t *testing.T, status int, body string) (*Lister, *[]*http.Request) {
	t.Helper()
	var reqs []*http.Request
	base := rtFunc(func(r *http.Request) (*http.Response, error) {
		reqs = append(reqs, r)
		return httpResponse(r, status, []byte(body), nil), nil
	})
	return NewLister(newPolicy(t, &stubSource{}, base)), &reqs
}

func TestListModels(t *testing.T) {
	const body = `{"models":[
		{"slug":"gpt-5.2","display_name":"GPT\u0007-5.2","visibility":"list","context_window":400000,
		 "input_modalities":["text","image"],"supported_reasoning_levels":[{"effort":"low"},{"effort":"high"},{"description":"no effort"}],"x_private":1},
		{"slug":"hidden","display_name":"Hidden","visibility":"hide"},
		{"slug":" padded","visibility":"list"},
		{"slug":"ctl\u0001","visibility":"list"},
		{"slug":"","visibility":"list"},
		{"slug":"bad\ufffd","visibility":"list"},
		{"slug":"gpt-4.1-mini","display_name":"Mini","visibility":"list","max_context_window":128000,"supported_reasoning_levels":[]}
	]}`
	lister, reqs := newTestLister(t, http.StatusOK, body)
	got, err := lister.ListModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []Model{
		{ID: "gpt-5.2", DisplayName: "GPT-5.2", ContextLimit: 400000, InputModalities: []string{"text", "image"},
			InputModalitiesKnown: true, Reasoning: true, ReasoningKnown: true, ReasoningEfforts: []string{"low", "high"}, ToolCall: true},
		{ID: "gpt-4.1-mini", DisplayName: "Mini", ContextLimit: 128000, ReasoningKnown: true, ToolCall: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("models = %+v", got)
	}
	r := (*reqs)[0]
	if len(*reqs) != 1 || r.Method != http.MethodGet || r.URL.String() != "https://api.openai.com/v1/models" ||
		r.Header.Get("Authorization") != "Bearer tok-1" || r.Header.Get("Accept") != "application/json" {
		t.Fatalf("request = %s %s %v", r.Method, r.URL, r.Header)
	}
	if lister.client.Timeout != modelsTimeout || lister.client.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("lister client")
	}
}

func TestListModelsDisplayNameTruncated(t *testing.T) {
	long := strings.Repeat("é", maxModelNameRunes+10)
	lister, _ := newTestLister(t, http.StatusOK, `{"models":[{"slug":"m","display_name":"`+long+`","visibility":"list"}]}`)
	got, err := lister.ListModels(context.Background())
	if err != nil || len(got) != 1 || got[0].DisplayName != strings.Repeat("é", maxModelNameRunes) || got[0].InputModalitiesKnown {
		t.Fatalf("models = %+v %v", got, err)
	}
	if !validModelID(strings.Repeat("a", maxModelIDRunes)) || validModelID(strings.Repeat("a", maxModelIDRunes+1)) {
		t.Fatal("slug length bound")
	}
}

func TestListModelsSanitizesModalitiesAndEfforts(t *testing.T) {
	long := strings.Repeat("x", maxModelIDRunes+5)
	body := `{"models":[{"slug":"m","visibility":"list",
		"input_modalities":["te\u001b[31mxt","\u0007","im\u202eage","` + long + `"],
		"supported_reasoning_levels":[{"effort":"lo\u0000w"},{"effort":"\u001b\u0008"},{"effort":"` + long + `"}]}]}`
	lister, _ := newTestLister(t, http.StatusOK, body)
	got, err := lister.ListModels(context.Background())
	if err != nil || len(got) != 1 {
		t.Fatalf("models = %+v %v", got, err)
	}
	bounded := strings.Repeat("x", maxModelIDRunes)
	if want := []string{"te[31mxt", "image", bounded}; !reflect.DeepEqual(got[0].InputModalities, want) || !got[0].InputModalitiesKnown {
		t.Fatalf("modalities = %q", got[0].InputModalities)
	}
	if want := []string{"low", bounded}; !reflect.DeepEqual(got[0].ReasoningEfforts, want) || !got[0].Reasoning {
		t.Fatalf("efforts = %q", got[0].ReasoningEfforts)
	}
}

func TestListModelsErrors(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusInternalServerError} {
		lister, _ := newTestLister(t, status, `{"error":"SECRET"}`)
		_, err := lister.ListModels(context.Background())
		var se *StatusError
		if !errors.As(err, &se) || se.StatusCode() != status || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("status %d: err = %v", status, err)
		}
	}
	lister, _ := newTestLister(t, http.StatusOK, `{"models":[],"pad":"`+strings.Repeat("a", maxModelsBodyBytes)+`"}`)
	if _, err := lister.ListModels(context.Background()); !errors.Is(err, errResponseTooLarge) {
		t.Fatalf("oversize err = %v", err)
	}
	lister, _ = newTestLister(t, http.StatusOK, `not json`)
	if _, err := lister.ListModels(context.Background()); !errors.Is(err, errMalformedResponse) {
		t.Fatalf("malformed err = %v", err)
	}
	lister, _ = newTestLister(t, http.StatusFound, ``)
	if _, err := lister.ListModels(context.Background()); !errors.Is(err, errRedirectRefused) {
		t.Fatalf("redirect err = %v", err)
	}
}
