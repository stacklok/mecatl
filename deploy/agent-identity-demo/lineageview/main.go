// Command lineageview is a demo-only viewer of the agent-identity audit
// trail. It reads the audit records the reference collector
// (deploy/mecak8s-audit-collector) uploads to the object-locked audit
// buckets, or local JSONL files, and serves them as JSON for Grafana and as
// a lineage page per tool call, walking each trail with the same lineage
// package as `mecak8s lineage`. It only lists and reads objects.
//
// `lineageview setup-buckets` is a one-shot admin command that creates the
// three buckets with object lock and a default COMPLIANCE retention.
//
// It is demo code: delete it with its directory.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Getenv, log); err != nil {
		log.Error("lineageview failed", "error", err)
		stop()
		os.Exit(1)
	}
}

// fileList is a repeatable --file flag.
type fileList []string

func (f *fileList) String() string     { return strings.Join(*f, ",") }
func (f *fileList) Set(v string) error { *f = append(*f, v); return nil }

// run is the command line: `serve` (the default) or `setup-buckets`.
func run(ctx context.Context, args []string, getenv func(string) string, log *slog.Logger) error {
	cmd := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	switch cmd {
	case "serve":
		return serve(ctx, args, getenv, log)
	case "setup-buckets":
		return setupBucketsCommand(ctx, args, getenv, log)
	default:
		return fmt.Errorf("unknown command %q: use serve or setup-buckets", cmd)
	}
}

func serve(ctx context.Context, args []string, getenv func(string) string, log *slog.Logger) error {
	fs := flag.NewFlagSet("lineageview serve", flag.ContinueOnError)
	listen := fs.String("listen", envOr(getenv, "LISTEN_ADDR", ":8080"), "address to serve on (LISTEN_ADDR)")
	var files fileList
	fs.Var(&files, "file", "read audit records from this local JSONL `PATH` instead of S3; repeatable (AUDIT_FILES, comma-separated)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if len(files) == 0 && getenv("AUDIT_FILES") != "" {
		for f := range strings.SplitSeq(getenv("AUDIT_FILES"), ",") {
			if f = strings.TrimSpace(f); f != "" {
				files = append(files, f)
			}
		}
	}

	st := newStore()
	var poll func(context.Context) error
	interval := time.Second
	if len(files) > 0 {
		st.source = "files: " + strings.Join(files, ", ")
		poll = func(context.Context) error { return st.loadFiles(files) }
		interval = 0 // files are read once
	} else {
		c, err := s3FromEnv(getenv)
		if err != nil {
			return err
		}
		session, schedule, standard := getenv("AUDIT_SESSION_BUCKET"), getenv("AUDIT_SCHEDULE_BUCKET"), getenv("AUDIT_STANDARD_BUCKET")
		if session == "" || schedule == "" || standard == "" {
			return errors.New("AUDIT_SESSION_BUCKET, AUDIT_SCHEDULE_BUCKET, and AUDIT_STANDARD_BUCKET are required (or pass --file)")
		}
		if v := getenv("POLL_INTERVAL"); v != "" {
			if interval, err = time.ParseDuration(v); err != nil || interval <= 0 {
				return fmt.Errorf("POLL_INTERVAL %q is not a positive duration", v)
			}
		}
		st.source = fmt.Sprintf("s3://%s, s3://%s, s3://%s (object-locked)", session, schedule, standard)
		p := &poller{s3: c, buckets: []string{session, schedule, standard}, store: st, log: log}
		poll = p.poll
	}

	go pollLoop(ctx, poll, interval, st, log)

	srv := &http.Server{
		Addr:              *listen,
		Handler:           newServer(st).routes(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("lineageview serving", "addr", *listen, "source", st.source)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return srv.Shutdown(shutdown)
}

// pollLoop polls until ctx ends, marking st ready after the first poll that
// succeeds; interval 0 polls until one succeeds, then stops.
func pollLoop(ctx context.Context, poll func(context.Context) error, interval time.Duration, st *store, log *slog.Logger) {
	retry := interval
	if retry == 0 {
		retry = 5 * time.Second
	}
	for {
		if err := poll(ctx); err != nil {
			log.Warn("poll failed", "error", err)
		} else {
			st.setReady()
			if interval == 0 {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(retry):
		}
	}
}

func setupBucketsCommand(ctx context.Context, args []string, getenv func(string) string, log *slog.Logger) error {
	fs := flag.NewFlagSet("lineageview setup-buckets", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	c, err := s3FromEnv(getenv)
	if err != nil {
		return err
	}
	buckets := map[string]int{}
	for _, b := range []struct {
		bucket, days string
		def          int
	}{
		{"AUDIT_SESSION_BUCKET", "AUDIT_SESSION_RETENTION_DAYS", 2},
		{"AUDIT_SCHEDULE_BUCKET", "AUDIT_SCHEDULE_RETENTION_DAYS", 3},
		{"AUDIT_STANDARD_BUCKET", "AUDIT_STANDARD_RETENTION_DAYS", 1},
	} {
		name := getenv(b.bucket)
		if name == "" {
			return fmt.Errorf("%s is required", b.bucket)
		}
		days := b.def
		if v := getenv(b.days); v != "" {
			if days, err = strconv.Atoi(v); err != nil || days < 1 {
				return fmt.Errorf("%s %q is not a positive number of days", b.days, v)
			}
		}
		buckets[name] = days
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	return setupBuckets(ctx, c, buckets, 2*time.Second, log)
}

// s3FromEnv returns the S3 client the AWS_* and S3_* variables configure.
// Credential values are never logged.
func s3FromEnv(getenv func(string) string) (*s3Client, error) {
	endpoint := getenv("S3_ENDPOINT")
	u, err := url.Parse(endpoint)
	if endpoint == "" || err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("S3_ENDPOINT %q must be an http(s) URL", endpoint)
	}
	creds := aws.Credentials{AccessKeyID: getenv("AWS_ACCESS_KEY_ID"), SecretAccessKey: getenv("AWS_SECRET_ACCESS_KEY")}
	if creds.AccessKeyID == "" || creds.SecretAccessKey == "" {
		return nil, errors.New("AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY are required")
	}
	return newS3Client(u, envOr(getenv, "S3_REGION", "us-east-1"), creds), nil
}

func envOr(getenv func(string) string, key, def string) string {
	if v := getenv(key); v != "" {
		return v
	}
	return def
}
