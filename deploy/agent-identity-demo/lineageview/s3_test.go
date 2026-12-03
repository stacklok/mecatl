package main

import (
	"context"
	"crypto/md5" //nolint:gosec // checks the Content-MD5 S3 requires.
	"encoding/base64"
	"encoding/xml"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
)

// fakeS3 is a path-style S3 store that lists two keys per page.
type fakeS3 struct {
	t       *testing.T
	mu      sync.Mutex
	buckets map[string]map[string][]byte
	gets    map[string]int
	// createStatus answers bucket creation, in turn, then 200.
	createStatus []int
	puts         []*http.Request
	putBodies    [][]byte
}

func newFakeS3(t *testing.T) (*fakeS3, *s3Client) {
	f := &fakeS3{t: t, buckets: map[string]map[string][]byte{}, gets: map[string]int{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	return f, newS3Client(u, "us-east-1", aws.Credentials{AccessKeyID: "AKIDTEST", SecretAccessKey: "secret-not-logged"})
}

func (f *fakeS3) put(bucket, key, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.buckets[bucket] == nil {
		f.buckets[bucket] = map[string][]byte{}
	}
	f.buckets[bucket][key] = []byte(body)
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a := r.Header.Get("Authorization"); !strings.HasPrefix(a, "AWS4-HMAC-SHA256 Credential=AKIDTEST/") || !strings.Contains(a, "/us-east-1/s3/aws4_request") ||
		r.Header.Get("X-Amz-Content-Sha256") == "" || r.Header.Get("X-Amz-Date") == "" {
		f.t.Errorf("%s %s is not SigV4-signed: Authorization %q", r.Method, r.URL, a)
		w.WriteHeader(http.StatusForbidden)
		return
	}
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	switch {
	case r.Method == http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		f.puts, f.putBodies = append(f.puts, r), append(f.putBodies, body)
		if _, lock := r.URL.Query()["object-lock"]; !lock && len(f.createStatus) > 0 {
			status := f.createStatus[0]
			f.createStatus = f.createStatus[1:]
			w.WriteHeader(status)
		}
	case key == "":
		if r.URL.Query().Get("list-type") != "2" {
			f.t.Errorf("list without list-type=2: %s", r.URL)
		}
		keys := slices.Sorted(maps.Keys(f.buckets[bucket]))
		start, _ := strconv.Atoi(r.URL.Query().Get("continuation-token"))
		end := min(start+2, len(keys))
		type content struct{ Key string }
		page := struct {
			XMLName               xml.Name `xml:"ListBucketResult"`
			IsTruncated           bool
			NextContinuationToken string    `xml:",omitempty"`
			Contents              []content `xml:"Contents"`
		}{IsTruncated: end < len(keys)}
		if page.IsTruncated {
			page.NextContinuationToken = strconv.Itoa(end)
		}
		for _, k := range keys[start:end] {
			page.Contents = append(page.Contents, content{k})
		}
		_ = xml.NewEncoder(w).Encode(page)
	default:
		body, ok := f.buckets[bucket][key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		f.gets[bucket+"/"+key]++
		_, _ = w.Write(body)
	}
}

func TestPollFetchesEachNewObjectOnce(t *testing.T) {
	fx := newFixture(t)
	lines := strings.SplitAfter(fx.buf.String(), "\n")
	fake, c := newFakeS3(t)
	// Five objects in the standard bucket: three listing pages.
	for i, chunk := range [][]string{lines[:3], lines[3:6], lines[6:9], lines[9:12], lines[12:15]} {
		fake.put("std", "records/ns/rel/2026/12/02/02000"+strconv.Itoa(i)+"-x.jsonl", strings.Join(chunk, ""))
	}
	fake.put("std", "unparsed/ns/rel/2026/12/02/020000-y.jsonl", "plain log line\n")
	fake.put("sess", "records/ns/rel/2026/12/02/020000-z.jsonl", strings.Join(lines[15:], ""))

	st := newStore()
	p := &poller{s3: c, buckets: []string{"sess", "std"}, store: st, log: discard}
	if err := p.poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := p.poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	for k, n := range fake.gets {
		if n != 1 {
			t.Errorf("%s fetched %d times, want once", k, n)
		}
	}
	if len(fake.gets) != 6 || fake.gets["std/unparsed/ns/rel/2026/12/02/020000-y.jsonl"] != 0 {
		t.Errorf("fetched %v, want the six record objects", fake.gets)
	}
	fake.mu.Unlock()

	st.mu.Lock()
	n, unparsed := len(st.current().rows), st.unparsed
	sessionBucket := st.records[fx.bobDecision].bucket
	st.mu.Unlock()
	if want := len(lines) - 2; n != want { // less the non-JSON line and the trailing empty split
		t.Fatalf("read %d records, want %d", n, want)
	}
	if unparsed != 2 || sessionBucket != "sess" {
		t.Fatalf("unparsed = %d, bucket of bob's decision = %q", unparsed, sessionBucket)
	}

	// A new object is fetched on the next poll; the others are not again.
	fake.put("std", "records/ns/rel/2026/12/02/030000-n.jsonl", `{"audit_id":"rec_new","type":"t","outcome":"success"}`+"\n")
	if err := p.poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	st.mu.Lock()
	_, ok := st.records["rec_new"]
	st.mu.Unlock()
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if !ok || fake.gets["std/records/ns/rel/2026/12/02/030000-n.jsonl"] != 1 || fake.gets["std/records/ns/rel/2026/12/02/020000-x.jsonl"] != 1 {
		t.Fatalf("after a new object: read %v, gets %v", ok, fake.gets)
	}
}

func TestPollSkipsAnOversizedObject(t *testing.T) {
	fake, c := newFakeS3(t)
	fake.put("std", "records/big.jsonl", strings.Repeat("x", maxObject+1))
	st := newStore()
	p := &poller{s3: c, buckets: []string{"std"}, store: st, log: discard}
	for range 2 {
		if err := p.poll(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if fake.gets["std/records/big.jsonl"] != 1 || !st.seen("std", "records/big.jsonl") {
		t.Fatalf("oversized object fetched %d times", fake.gets["std/records/big.jsonl"])
	}
}

func TestSetupBucketsLocksEachBucket(t *testing.T) {
	fake, c := newFakeS3(t)
	// The store is not up yet, then one bucket exists already.
	fake.createStatus = []int{http.StatusServiceUnavailable, http.StatusConflict}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := setupBuckets(ctx, c, map[string]int{"mecatl-audit-session": 2, "mecatl-audit-standard": 1}, time.Millisecond, discard); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	creates, locks := map[string]int{}, map[string]string{}
	for i, r := range fake.puts {
		bucket := strings.TrimPrefix(r.URL.Path, "/")
		if _, lock := r.URL.Query()["object-lock"]; !lock {
			if r.Header.Get("X-Amz-Bucket-Object-Lock-Enabled") != "true" {
				t.Errorf("create %s without object lock: %v", bucket, r.Header)
			}
			creates[bucket]++
			continue
		}
		body := fake.putBodies[i]
		sum := md5.Sum(body) //nolint:gosec // see the import.
		if r.Header.Get("Content-MD5") != base64.StdEncoding.EncodeToString(sum[:]) {
			t.Errorf("lock %s: Content-MD5 %q does not match its body", bucket, r.Header.Get("Content-MD5"))
		}
		locks[bucket] = string(body)
	}
	if creates["mecatl-audit-session"]+creates["mecatl-audit-standard"] != 3 {
		t.Errorf("creates = %v, want one retry after 503", creates)
	}
	for bucket, days := range map[string]string{"mecatl-audit-session": "2", "mecatl-audit-standard": "1"} {
		if !strings.Contains(locks[bucket], "<Mode>COMPLIANCE</Mode><Days>"+days+"</Days>") {
			t.Errorf("lock %s = %q, want COMPLIANCE for %s days", bucket, locks[bucket], days)
		}
	}
}

func TestSetupBucketsGivesUpWhenTheStoreNeverAnswers(t *testing.T) {
	c := newS3Client(&url.URL{Scheme: "http", Host: "127.0.0.1:1"}, "us-east-1", aws.Credentials{AccessKeyID: "a", SecretAccessKey: "b"})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := setupBuckets(ctx, c, map[string]int{"b": 1}, time.Millisecond, discard); err == nil {
		t.Fatal("setupBuckets succeeded without a store")
	}
}

func TestS3FromEnvChecksItsSettings(t *testing.T) {
	env := map[string]string{"S3_ENDPOINT": "http://store:8333", "AWS_ACCESS_KEY_ID": "a", "AWS_SECRET_ACCESS_KEY": "b"}
	getenv := func(k string) string { return env[k] }
	c, err := s3FromEnv(getenv)
	if err != nil || c.region != "us-east-1" {
		t.Fatalf("s3FromEnv = %v, %v", c, err)
	}
	for _, bad := range []map[string]string{
		{"S3_ENDPOINT": "store:8333", "AWS_ACCESS_KEY_ID": "a", "AWS_SECRET_ACCESS_KEY": "b"},
		{"S3_ENDPOINT": "http://store:8333", "AWS_ACCESS_KEY_ID": "a"},
	} {
		if _, err := s3FromEnv(func(k string) string { return bad[k] }); err == nil {
			t.Errorf("s3FromEnv(%v) succeeded", bad)
		}
	}
}
