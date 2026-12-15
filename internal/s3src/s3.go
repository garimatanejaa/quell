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
//
// url may name time folders with placeholders, for buckets laid out by
// date and hour (logs/2026-12-09/00/booking-service/):
//
//	s3://bucket/logs/{date}/{hour}/booking-service/
//
// {date} is 2006-01-02, {hour} 00-23, and {yyyy}, {mm}, {dd} the parts of
// a date, all in UTC. Only the folders from since up to now are listed,
// so a bucket with years of logs costs no more than the hours asked for.
func List(ctx context.Context, url string, since time.Time) ([]Object, error) {
	prefixes, err := Expand(url, since, time.Now())
	if err != nil {
		return nil, err
	}
	var all []Object
	for _, p := range prefixes {
		objs, err := listPrefix(ctx, p, since)
		if err != nil {
			return nil, err
		}
		all = append(all, objs...)
	}
	sortObjects(all)
	return all, nil
}

var placeholders = []string{"{date}", "{hour}", "{yyyy}", "{mm}", "{dd}"}

// HasTime reports whether url names time folders with placeholders.
func HasTime(url string) bool {
	for _, p := range placeholders {
		if strings.Contains(url, p) {
			return true
		}
	}
	return false
}

// Expand turns a url with time placeholders into the prefixes for every
// hour (or day, without {hour}) from since through until, in UTC.
func Expand(url string, since, until time.Time) ([]string, error) {
	if !HasTime(url) {
		return []string{url}, nil
	}
	if since.IsZero() {
		return nil, fmt.Errorf("%s has time folders in it: say how far back to read with --since (such as 1h)", url)
	}
	if until.Sub(since) > 31*24*time.Hour {
		return nil, errors.New("--since reaches back more than 31 days; read fewer folders at a time")
	}
	step := time.Hour
	if !strings.Contains(url, "{hour}") {
		step = 24 * time.Hour
	}
	var out []string
	seen := map[string]bool{}
	for t := since.UTC().Truncate(step); !t.After(until.UTC()); t = t.Add(step) {
		p := strings.NewReplacer(
			"{date}", t.Format("2006-01-02"), "{hour}", t.Format("15"),
			"{yyyy}", t.Format("2006"), "{mm}", t.Format("01"), "{dd}", t.Format("02"),
		).Replace(url)
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out, nil
}

func sortObjects(objs []Object) {
	sort.SliceStable(objs, func(i, j int) bool {
		if !objs[i].LastModified.Equal(objs[j].LastModified) {
			return objs[i].LastModified.Before(objs[j].LastModified)
		}
		return objs[i].Key < objs[j].Key
	})
}

func listPrefix(ctx context.Context, url string, since time.Time) ([]Object, error) {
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
	return objs, nil
}

// Get reads one object whole (log exports are small: a few MB at most).
func Get(ctx context.Context, o Object) ([]byte, error) {
	return run(ctx, "s3", "cp", "--quiet", o.URL(), "-")
}

// get reads one object; tests replace it.
var get = Get

// Fetch reads objects several at a time and hands them to fn in order,
// so reading overlaps the network. At most workers objects are held at
// once, counting those read but not yet handed to fn, so a slow fn
// doesn't let downloads pile up in memory.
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
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	launched := make(chan struct{})
	// Return only once every download has stopped, also after an error.
	defer func() {
		cancel()
		<-launched
		wg.Wait()
	}()
	go func() {
		defer close(launched)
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
				b, err := get(ctx, o)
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
		// Only now is the object's slot free for the next download.
		<-sem
	}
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
