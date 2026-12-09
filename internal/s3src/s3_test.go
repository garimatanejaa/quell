package s3src_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/garimatanejaa/quell/internal/s3src"
	"github.com/garimatanejaa/quell/internal/s3src/s3test"
)

func gz(t *testing.T, path, text string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	zw.Write([]byte(text))
	zw.Close()
	os.WriteFile(path, b.Bytes(), 0o644)
}

func TestListAndFetch(t *testing.T) {
	dir := t.TempDir()
	gz(t, filepath.Join(dir, "catalyst/20/a.gz"), "second\n")
	gz(t, filepath.Join(dir, "catalyst/10/b.gz"), "first\n")
	gz(t, filepath.Join(dir, "other/10/c.gz"), "not this\n")
	s3test.FakeCLI(t, dir)

	objs, err := s3src.List(context.Background(), "s3://logs/catalyst/", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 2 || objs[0].Key != "catalyst/10/b.gz" {
		t.Fatalf("objs = %+v", objs)
	}
	recent, _ := s3src.List(context.Background(), "s3://logs/catalyst/", time.Date(2026, 12, 9, 0, 15, 0, 0, time.UTC))
	if len(recent) != 1 || recent[0].Key != "catalyst/20/a.gz" {
		t.Fatalf("since filter: %+v", recent)
	}
	var got []string
	err = s3src.Fetch(context.Background(), objs, 4, func(o s3src.Object, b []byte) error {
		zr, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return err
		}
		var s strings.Builder
		buf := make([]byte, 64)
		n, _ := zr.Read(buf)
		s.Write(buf[:n])
		got = append(got, strings.TrimSpace(s.String()))
		return nil
	})
	if err != nil || strings.Join(got, ",") != "first,second" {
		t.Errorf("fetched %v, err %v", got, err)
	}
}

func TestSplit(t *testing.T) {
	b, p, err := s3src.Split("s3://bucket/a/b/")
	if err != nil || b != "bucket" || p != "a/b/" {
		t.Errorf("%q %q %v", b, p, err)
	}
	if _, _, err := s3src.Split("s3://"); err == nil {
		t.Error("empty bucket accepted")
	}
}
