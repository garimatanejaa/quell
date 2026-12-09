package main

import (
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/garimatanejaa/quell/internal/s3src/s3test"
)

func TestPatternsStraightFromS3(t *testing.T) {
	dir := t.TempDir()
	for i, name := range []string{"catalyst/10/a.gz", "catalyst/20/b.gz"} {
		var b bytes.Buffer
		zw := gzip.NewWriter(&b)
		for k := 0; k < 50; k++ {
			zw.Write([]byte(`{"msg":"getHubById hubId ` + string(rune('0'+k%10)) + `","deployment_name":"catalyst","level":"INFO"}` + "\n"))
		}
		if i == 1 {
			zw.Write([]byte(`{"msg":"Area not found","deployment_name":"catalyst","level":"ERROR"}` + "\n"))
		}
		zw.Close()
		os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o755)
		os.WriteFile(filepath.Join(dir, name), b.Bytes(), 0o644)
	}
	s3test.FakeCLI(t, dir)

	var out, errb bytes.Buffer
	if err := run([]string{"patterns", "s3://logs/catalyst/"}, strings.NewReader(""), &out, &errb); err != nil {
		t.Fatalf("%v\n%s", err, errb.String())
	}
	if !strings.Contains(out.String(), "101 lines") || !strings.Contains(out.String(), "Area not found") {
		t.Errorf("output:\n%s", out.String())
	}

	// --since keeps only the newer object (the fake dates b.gz 00:20).
	out.Reset()
	if err := run([]string{"patterns", "--since", "2026-12-09T00:15:00Z", "s3://logs/catalyst/"}, strings.NewReader(""), &out, &errb); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "51 lines") {
		t.Errorf("since:\n%s", out.String())
	}
	if err := run([]string{"patterns", "s3://logs/nothing/"}, strings.NewReader(""), &out, &errb); err == nil || !strings.Contains(err.Error(), "nothing under") {
		t.Errorf("empty prefix: %v", err)
	}
}
