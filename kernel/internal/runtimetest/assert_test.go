package runtimetest

import (
	"context"
	"runtime"
	"strings"
	"sync"
	"testing"

	groupid "github.com/stacklok/mecatl/kernel/resourcegroup/id"
	"github.com/stacklok/mecatl/kernel/sessionruntime"
)

const testSecret = "sk-sentinel-never-leak-9f8e7d"

// fatalRecorder captures Fatal calls so wrapper failure paths can be asserted.
type fatalRecorder struct {
	testing.TB
	msg string
}

func (*fatalRecorder) Helper() {}

func (f *fatalRecorder) Fatal(args ...any) {
	parts := make([]string, len(args))
	for i, a := range args {
		switch v := a.(type) {
		case string:
			parts[i] = v
		case error:
			parts[i] = v.Error()
		}
	}
	f.msg = strings.TrimSpace(strings.Join(parts, " "))
	runtime.Goexit()
}

func captureFatal(t *testing.T, fn func(testing.TB)) string {
	t.Helper()
	rec := &fatalRecorder{TB: t}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		fn(rec)
	}()
	wg.Wait()
	return rec.msg
}

func TestCheckNoSecrets(t *testing.T) {
	clean := [][]byte{[]byte("alpha marker-xyz beta"), []byte("gamma")}
	leaky := [][]byte{[]byte("alpha"), []byte("prefix " + testSecret + " suffix")}

	tests := []struct {
		name        string
		blobs       [][]byte
		mustContain string
		needles     []string
		wantErr     string // empty means success
	}{
		{name: "clean with marker", blobs: clean, mustContain: "marker-xyz", needles: []string{testSecret}},
		{name: "clean without marker requirement", blobs: clean, needles: []string{testSecret}},
		{name: "empty needle skipped beside real one", blobs: clean, needles: []string{"", testSecret}},
		{name: "no blobs", needles: []string{testSecret}, wantErr: "no bytes captured"},
		{name: "nil needles", blobs: clean, wantErr: "no non-empty secret needles"},
		{name: "all needles empty", blobs: clean, needles: []string{"", ""}, wantErr: "no non-empty secret needles"},
		{name: "needle present", blobs: leaky, needles: []string{testSecret}, wantErr: "blob 1 leaked secret needle #0 (29 bytes)"},
		{name: "second needle present", blobs: leaky, needles: []string{"absent", testSecret}, wantErr: "needle #1"},
		{name: "marker absent", blobs: clean, mustContain: "missing-marker", needles: []string{testSecret}, wantErr: "missing-marker"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkNoSecrets("scan", tt.blobs, tt.mustContain, tt.needles...)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("checkNoSecrets = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("checkNoSecrets = %v, want error containing %q", err, tt.wantErr)
			}
			if !strings.HasPrefix(err.Error(), "scan: ") {
				t.Fatalf("error %q does not name the label", err)
			}
			if strings.Contains(err.Error(), testSecret) {
				t.Fatalf("error %q echoes the raw secret", err)
			}
		})
	}
}

func TestAssertNoSecretsPasses(t *testing.T) {
	AssertNoSecrets(t, "scan", [][]byte{[]byte("marker-xyz")}, "marker-xyz", testSecret)
}

func TestAssertNoSecretsFails(t *testing.T) {
	tests := []struct {
		name        string
		blobs       [][]byte
		mustContain string
		needles     []string
		wantSubstr  string
	}{
		{
			name:       "leaky blob",
			blobs:      [][]byte{[]byte("clean"), []byte("oops " + testSecret)},
			needles:    []string{testSecret},
			wantSubstr: "blob 1 leaked secret needle #0",
		},
		{
			name:        "missing marker",
			blobs:       [][]byte{[]byte("clean")},
			mustContain: "required-marker",
			needles:     []string{testSecret},
			wantSubstr:  "required-marker",
		},
		{
			name:       "empty blobs",
			needles:    []string{testSecret},
			wantSubstr: "no bytes captured",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := captureFatal(t, func(tb testing.TB) {
				AssertNoSecrets(tb, "scan", tt.blobs, tt.mustContain, tt.needles...)
			})
			if !strings.Contains(msg, tt.wantSubstr) {
				t.Fatalf("AssertNoSecrets fatal = %q, want substring %q", msg, tt.wantSubstr)
			}
			if strings.Contains(msg, testSecret) {
				t.Fatalf("AssertNoSecrets fatal %q disclosed raw secret", msg)
			}
		})
	}
}

func TestLastRunEndedFailsWhenAbsent(t *testing.T) {
	ctx := context.Background()
	store := NewRecordingStore(nil)
	mgr := NewManager(t, store, nil)
	group, err := mgr.Load(ctx, groupid.NewGroupID())
	if err != nil {
		t.Fatalf("mgr.Load: %v", err)
	}
	rt, _ := CreateRuntime(t, ctx, group, sessionruntime.Config{})
	snap, err := rt.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	msg := captureFatal(t, func(tb testing.TB) {
		LastRunEnded(tb, snap)
	})
	if msg != "no RunEnded record found in snapshot" {
		t.Fatalf("LastRunEnded fatal = %q", msg)
	}
}

func TestContainsSecret(t *testing.T) {
	data := []byte("has needle-b here")
	tests := []struct {
		name    string
		data    []byte
		needles []string
		want    bool
	}{
		{name: "match", data: data, needles: []string{"needle-b"}, want: true},
		{name: "miss", data: data, needles: []string{"needle-a"}},
		{name: "empty needle ignored", data: data, needles: []string{""}},
		{name: "empty needle beside match", data: data, needles: []string{"", "needle-b"}, want: true},
		{name: "nil needles", data: data},
		{name: "nil data", needles: []string{"needle-b"}},
		{name: "multiple needles second matches", data: data, needles: []string{"needle-a", "needle-b"}, want: true},
		{name: "multiple needles none match", data: data, needles: []string{"needle-a", "needle-c"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ContainsSecret(tt.data, tt.needles...); got != tt.want {
				t.Fatalf("ContainsSecret = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestFindSecret(t *testing.T) {
	blobs := [][]byte{[]byte("nothing"), []byte("has needle-b here")}
	bi, ni, ok := findSecret(blobs, "needle-a", "", "needle-b")
	if !ok || bi != 1 || ni != 2 {
		t.Fatalf("findSecret = %d, %d, %v; want 1, 2, true", bi, ni, ok)
	}
	if _, _, ok := findSecret(blobs, ""); ok {
		t.Fatal("empty needle matched")
	}
}
