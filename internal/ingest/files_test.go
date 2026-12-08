package ingest

import (
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestExpandAndOpenGzip(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "2026", "12", "07")
	os.MkdirAll(sub, 0o755)
	os.MkdirAll(filepath.Join(dir, ".hidden"), 0o755)
	os.WriteFile(filepath.Join(dir, ".hidden", "x.log"), []byte("no\n"), 0o644)
	os.WriteFile(filepath.Join(sub, "b.log"), []byte("plain line\n"), 0o644)

	// An export file with two gzip members and no .gz in its name.
	f, _ := os.Create(filepath.Join(sub, "a_000000000"))
	for _, s := range []string{"first line\n", "second line\n"} {
		zw := gzip.NewWriter(f)
		zw.Write([]byte(s))
		zw.Close()
	}
	f.Close()

	files, err := Expand([]string{dir})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || filepath.Base(files[0]) != "a_000000000" {
		t.Fatalf("files = %v", files)
	}
	rc, err := Open(files[0])
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "first line\nsecond line\n" {
		t.Errorf("read %q", b)
	}
	rc, _ = Open(files[1])
	b, _ = io.ReadAll(rc)
	rc.Close()
	if string(b) != "plain line\n" {
		t.Errorf("read %q", b)
	}
}
