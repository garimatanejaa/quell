// Package s3src reads logs straight from S3, such as the exports Fluent
// Bit or CloudWatch write there, without downloading them first.
//
// It drives the AWS CLI ("aws") rather than an SDK, so it works with
// however you already sign in: SSO, a profile (AWS_PROFILE), a role or
// environment keys. Quell holds no credentials of its own.
package s3src

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"
)

// CLI is the AWS CLI command. Tests point it at a fake.
var CLI = "aws"

// IsURL reports whether a path names S3 (s3://bucket/prefix).
func IsURL(path string) bool { return strings.HasPrefix(path, "s3://") }

// Object is one file in S3.
type Object struct {
	Bucket, Key  string
	Size         int64
	LastModified time.Time
}

// URL is the object's s3:// address.
func (o Object) URL() string { return "s3://" + o.Bucket + "/" + o.Key }

// Split parses s3://bucket/prefix.
func Split(url string) (bucket, prefix string, err error) {
	rest, ok := strings.CutPrefix(url, "s3://")
	if !ok || rest == "" {
		return "", "", fmt.Errorf("%q is not an s3:// address", url)
	}
	bucket, prefix, _ = strings.Cut(rest, "/")
	if bucket == "" {
		return "", "", fmt.Errorf("%q names no bucket", url)
	}
	return bucket, prefix, nil
}

// List returns the objects under url, oldest first, keeping only those
// written at or after since (zero keeps all).
func List(ctx context.Context, url string, since time.Time) ([]Object, error) {
	bucket, prefix, err := Split(url)
	if err != nil {
		return nil, err
	}
	out, err := run(ctx, "s3api", "list-objects-v2", "--bucket", bucket, "--prefix", prefix,
		"--output", "json", "--query", "Contents[].{Key: Key, Size: Size, LastModified: LastModified}")
	if err != nil {
		return nil, err
	}
	var items []struct {
		Key          string
		Size         int64
		LastModified time.Time
	}
	if s := bytes.TrimSpace(out); len(s) > 0 && string(s) != "null" {
		if err := json.Unmarshal(s, &items); err != nil {
			return nil, fmt.Errorf("reading the list of %s: %w", url, err)
		}
	}
	var objs []Object
	for _, it := range items {
		if strings.HasSuffix(it.Key, "/") || it.Size == 0 {
			continue // folder markers
		}
		if !since.IsZero() && it.LastModified.Before(since) {
			continue
		}
		objs = append(objs, Object{Bucket: bucket, Key: it.Key, Size: it.Size, LastModified: it.LastModified})
	}
	sort.SliceStable(objs, func(i, j int) bool {
		if !objs[i].LastModified.Equal(objs[j].LastModified) {
			return objs[i].LastModified.Before(objs[j].LastModified)
		}
		return objs[i].Key < objs[j].Key
	})
	return objs, nil
}

// Get reads one object whole (log exports are small: a few MB at most).
func Get(ctx context.Context, o Object) ([]byte, error) {
	return run(ctx, "s3", "cp", "--quiet", o.URL(), "-")
}

// Fetch reads objects several at a time and hands them to fn in order,
// so reading overlaps the network.
func Fetch(ctx context.Context, objs []Object, workers int, fn func(Object, []byte) error) error {
	if workers < 1 {
		workers = 8
	}
	type result struct {
		data []byte
		err  error
	}
	results := make([]chan result, len(objs))
	for i := range results {
		results[i] = make(chan result, 1)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	go func() {
		for i, o := range objs {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				results[i] <- result{err: ctx.Err()}
				continue
			}
			wg.Add(1)
			go func(i int, o Object) {
				defer wg.Done()
				defer func() { <-sem }()
				b, err := Get(ctx, o)
				results[i] <- result{b, err}
			}(i, o)
		}
	}()
	for i, o := range objs {
		r := <-results[i]
		if r.err != nil {
			return fmt.Errorf("%s: %w", o.URL(), r.err)
		}
		if err := fn(o, r.data); err != nil {
			return err
		}
	}
	wg.Wait()
	return nil
}

// Reader wraps object data so callers can treat it like an opened file.
func Reader(b []byte) io.ReadCloser { return io.NopCloser(bytes.NewReader(b)) }

func run(ctx context.Context, args ...string) ([]byte, error) {
	if _, err := exec.LookPath(CLI); err != nil {
		return nil, errors.New("reading s3:// needs the AWS CLI (https://aws.amazon.com/cli/), signed in the way you normally use it (aws sso login, AWS_PROFILE, …)")
	}
	cmd := exec.CommandContext(ctx, CLI, args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}
		if strings.Contains(msg, "Token has expired") || strings.Contains(msg, "SSO") && strings.Contains(msg, "expired") {
			msg += "\n(run: aws sso login)"
		}
		return nil, fmt.Errorf("aws %s: %s", args[0]+" "+args[1], msg)
	}
	return out.Bytes(), nil
}
