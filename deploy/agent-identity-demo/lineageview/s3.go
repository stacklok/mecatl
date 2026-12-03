package main

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // S3 requires Content-MD5 on object-lock writes; it is not a security hash here.
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

const (
	// maxObject bounds one audit object the viewer reads.
	maxObject = 32 << 20
	// maxResponse bounds any other S3 response body.
	maxResponse = 4 << 20
	// unparsedPrefix holds the collector's lines that are not audit events.
	unparsedPrefix = "unparsed/"
)

// errTooLarge is the error of an object larger than maxObject.
var errTooLarge = errors.New("object is larger than 32 MiB")

// s3Client sends path-style S3 requests signed with SigV4.
type s3Client struct {
	endpoint *url.URL
	region   string
	creds    aws.Credentials
	signer   *v4.Signer
	http     *http.Client
}

func newS3Client(endpoint *url.URL, region string, creds aws.Credentials) *s3Client {
	return &s3Client{
		endpoint: endpoint, region: region, creds: creds,
		// S3 does not escape the path a second time when signing.
		signer: v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true }),
		http:   &http.Client{Timeout: time.Minute},
	}
}

// do sends one request to bucket (and key, when set) and returns its status
// and up to limit bytes of its body, or errTooLarge past that. A body carries
// Content-MD5.
func (c *s3Client) do(ctx context.Context, method, bucket, key string, query url.Values, body []byte, headers map[string]string, limit int64) (int, []byte, error) {
	u := *c.endpoint
	u.Path = strings.TrimSuffix(u.Path, "/") + "/" + bucket
	if key != "" {
		u.Path += "/" + key
	}
	u.RawPath = ""
	u.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if body != nil {
		sum := md5.Sum(body) //nolint:gosec // see the import.
		req.Header.Set("Content-MD5", base64.StdEncoding.EncodeToString(sum[:]))
	}
	payload := sha256.Sum256(body)
	payloadHash := hex.EncodeToString(payload[:])
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if err := c.signer.SignHTTP(ctx, c.creds, req, payloadHash, "s3", c.region, time.Now()); err != nil {
		return 0, nil, fmt.Errorf("sign %s %s: %w", method, u.Path, err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("%s %s: %w", method, u.Path, err)
	}
	if int64(len(data)) > limit {
		return resp.StatusCode, nil, errTooLarge
	}
	return resp.StatusCode, data, nil
}

// list returns every key in bucket, following continuation tokens.
func (c *s3Client) list(ctx context.Context, bucket string) ([]string, error) {
	var keys []string
	token := ""
	for {
		q := url.Values{"list-type": {"2"}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		status, body, err := c.do(rctx, http.MethodGet, bucket, "", q, nil, nil, maxResponse)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("list %s: %w", bucket, err)
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("list %s: status %d: %s", bucket, status, snippet(body))
		}
		var page struct {
			IsTruncated           bool   `xml:"IsTruncated"`
			NextContinuationToken string `xml:"NextContinuationToken"`
			Contents              []struct {
				Key string `xml:"Key"`
			} `xml:"Contents"`
		}
		if err := xml.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("list %s: %w", bucket, err)
		}
		for _, o := range page.Contents {
			keys = append(keys, o.Key)
		}
		if !page.IsTruncated {
			return keys, nil
		}
		if page.NextContinuationToken == "" || page.NextContinuationToken == token {
			return nil, fmt.Errorf("list %s: truncated listing without a new continuation token", bucket)
		}
		token = page.NextContinuationToken
	}
}

// get returns object key of bucket, at most maxObject bytes.
func (c *s3Client) get(ctx context.Context, bucket, key string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	status, body, err := c.do(ctx, http.MethodGet, bucket, key, nil, nil, nil, maxObject)
	if err != nil {
		return nil, fmt.Errorf("get %s/%s: %w", bucket, key, err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("get %s/%s: status %d: %s", bucket, key, status, snippet(body))
	}
	return body, nil
}

// snippet is the start of an error body, for a log line.
func snippet(b []byte) string {
	if len(b) > 200 {
		b = b[:200]
	}
	return strings.ToValidUTF8(string(b), "?")
}

// poller fetches the objects of buckets that store has not seen. Objects
// are object-locked, so each is fetched once.
type poller struct {
	s3      *s3Client
	buckets []string
	store   *store
	log     *slog.Logger
}

func (p *poller) poll(ctx context.Context) error {
	var errs []error
	for _, bucket := range p.buckets {
		keys, err := p.s3.list(ctx, bucket)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, key := range keys {
			if p.store.seen(bucket, key) {
				continue
			}
			if strings.HasPrefix(strings.TrimPrefix(key, "/"), unparsedPrefix) {
				p.store.addUnparsedObject(bucket, key)
				continue
			}
			body, err := p.s3.get(ctx, bucket, key)
			if errors.Is(err, errTooLarge) {
				p.log.Warn("skipping audit object", "bucket", bucket, "key", key, "error", err)
				p.store.addObject(bucket, key, nil)
				continue
			}
			if err != nil {
				errs = append(errs, err)
				continue
			}
			p.store.addObject(bucket, key, body)
		}
	}
	return errors.Join(errs...)
}

// setupBuckets creates each bucket with object lock enabled and sets its
// default COMPLIANCE retention in days, retrying every retry until the store
// answers or ctx ends. An existing bucket is kept.
func setupBuckets(ctx context.Context, c *s3Client, buckets map[string]int, retry time.Duration, log *slog.Logger) error {
	for bucket, days := range buckets {
		err := retrying(ctx, retry, log, "create bucket "+bucket, func() error {
			status, body, err := c.do(ctx, http.MethodPut, bucket, "", nil, nil,
				map[string]string{"x-amz-bucket-object-lock-enabled": "true"}, maxResponse)
			switch {
			case err != nil:
				return err
			case status == http.StatusOK, status == http.StatusConflict: // BucketAlreadyOwnedByYou
				return nil
			default:
				return fmt.Errorf("status %d: %s", status, snippet(body))
			}
		})
		if err != nil {
			return err
		}
		lock := fmt.Appendf(nil, `<ObjectLockConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><ObjectLockEnabled>Enabled</ObjectLockEnabled><Rule><DefaultRetention><Mode>COMPLIANCE</Mode><Days>%d</Days></DefaultRetention></Rule></ObjectLockConfiguration>`, days)
		err = retrying(ctx, retry, log, "lock bucket "+bucket, func() error {
			status, body, err := c.do(ctx, http.MethodPut, bucket, "", url.Values{"object-lock": {""}}, lock, nil, maxResponse)
			switch {
			case err != nil:
				return err
			case status == http.StatusOK:
				return nil
			default:
				return fmt.Errorf("status %d: %s", status, snippet(body))
			}
		})
		if err != nil {
			return err
		}
		log.Info("bucket ready", "bucket", bucket, "retention", "COMPLIANCE", "days", days)
	}
	return nil
}

// retrying calls f until it succeeds or ctx ends.
func retrying(ctx context.Context, every time.Duration, log *slog.Logger, what string, f func() error) error {
	for {
		err := f()
		if err == nil {
			return nil
		}
		log.Warn("retrying", "step", what, "error", err)
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: %w (last error: %w)", what, ctx.Err(), err)
		case <-time.After(every):
		}
	}
}
