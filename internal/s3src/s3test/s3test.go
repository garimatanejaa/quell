// Package s3test fakes the AWS CLI for tests: a shell script that serves a
// folder as the bucket "logs".
package s3test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/garimatanejaa/quell/internal/s3src"
)

// FakeCLI installs a fake aws command serving files from dir as bucket
// "logs". Objects under logs/ are dated by their file's time; others by
// the first two digits in their key (catalyst/20/x.gz is 00:20 on Dec 9).
// It answers the two calls Quell makes.
func FakeCLI(t *testing.T, dir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake aws is a shell script")
	}
	bin := t.TempDir()
	script := `#!/bin/sh
root="` + dir + `"
if [ "$1" = "s3api" ]; then
  # list-objects-v2 --bucket logs --prefix P ...
  prefix="$6"
  printf '['
  sep=""
  for f in $(cd "$root" && find . -type f | sed 's#^\./##' | sort); do
    case "$f" in "$prefix"*) ;; *) continue ;; esac
    size=$(wc -c < "$root/$f" | tr -d ' ')
    case "$f" in
      logs/*) mod=$(date -u -r "$root/$f" +%Y-%m-%dT%H:%M:%S+00:00) ;;
      *) mod="2026-12-09T00:$(echo "$f" | sed 's/[^0-9]//g' | cut -c1-2):00+00:00" ;;
    esac
    printf '%s{"Key":"%s","Size":%s,"LastModified":"%s"}' "$sep" "$f" "$size" "$mod"
    sep=","
  done
  printf ']'
  exit 0
fi
if [ "$1" = "s3" ] && [ "$2" = "cp" ]; then
  key=$(echo "$4" | sed 's#^s3://logs/##')
  cat "$root/$key"
  exit $?
fi
echo "unexpected: $*" >&2
exit 2
`
	p := filepath.Join(bin, "aws")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := s3src.CLI
	s3src.CLI = p
	t.Cleanup(func() { s3src.CLI = old })
}
