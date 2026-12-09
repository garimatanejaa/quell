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

func TestExpandTimeFolders(t *testing.T) {
	until := time.Date(2026, 12, 9, 2, 10, 0, 0, time.UTC)
	got, err := s3src.Expand("s3://logs.prod/logs/{date}/{hour}/booking-service/", until.Add(-2*time.Hour), until)
	want := []string{
		"s3://logs.prod/logs/2026-12-09/00/booking-service/",
		"s3://logs.prod/logs/2026-12-09/01/booking-service/",
		"s3://logs.prod/logs/2026-12-09/02/booking-service/",
	}
	if err != nil || strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("got %v, %v", got, err)
	}
	// Across midnight, in UTC whatever the local zone.
	ist := time.FixedZone("IST", 5*3600+1800)
	got, _ = s3src.Expand("s3://b/logs/{date}/{hour}/", time.Date(2026, 12, 9, 5, 0, 0, 0, ist), time.Date(2026, 12, 9, 5, 45, 0, 0, ist))
	if strings.Join(got, " ") != "s3://b/logs/2026-12-08/23/ s3://b/logs/2026-12-09/00/" {
		t.Errorf("midnight: %v", got)
	}
	if _, err := s3src.Expand("s3://b/logs/{date}/", time.Time{}, until); err == nil || !strings.Contains(err.Error(), "--since") {
		t.Errorf("no since: %v", err)
	}
	if got, _ := s3src.Expand("s3://b/plain/", time.Time{}, until); len(got) != 1 {
		t.Errorf("plain: %v", got)
	}
}

func TestListTimeFolders(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	gz(t, filepath.Join(dir, "logs", now.Format("2006-01-02"), now.Format("15"), "booking-service", "a.gz"), "x\n")
	gz(t, filepath.Join(dir, "logs", "2020-01-01", "00", "booking-service", "old.gz"), "y\n")
	s3test.FakeCLI(t, dir)
	objs, err := s3src.List(context.Background(), "s3://logs/logs/{date}/{hour}/booking-service/", now.Add(-30*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 1 || !strings.HasSuffix(objs[0].Key, "booking-service/a.gz") {
		t.Errorf("objs = %+v", objs)
	}
}
