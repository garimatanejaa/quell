package tail

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type harness struct {
	t      *testing.T
	path   string
	lines  chan Line
	cancel context.CancelFunc
	done   chan error
}

func start(t *testing.T, content string, opt Options) *harness {
	t.Helper()
	path := filepath.Join(t.TempDir(), "app.log")
	if content != "" {
		write(t, path, content, false)
	}
	opt.Poll = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	h := &harness{t: t, path: path, lines: make(chan Line, 100), cancel: cancel, done: make(chan error, 1)}
	go func() { h.done <- Follow(ctx, path, opt, h.lines) }()
	t.Cleanup(func() {
		cancel()
		if err := <-h.done; err != nil {
			t.Errorf("Follow returned %v", err)
		}
	})
	return h
}

func write(t *testing.T, path, s string, appendTo bool) {
	t.Helper()
	flag := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	if appendTo {
		flag = os.O_CREATE | os.O_WRONLY | os.O_APPEND
	}
	f, err := os.OpenFile(path, flag, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
	f.Close()
}

// expect reads the next text lines, skipping the caught-up marker.
func (h *harness) expect(want ...string) []Line {
	h.t.Helper()
	var got []Line
	for len(got) < len(want) {
		select {
		case l := <-h.lines:
			if l.CaughtUp {
				continue
			}
			got = append(got, l)
		case <-time.After(2 * time.Second):
			h.t.Fatalf("timed out; got %d of %d lines: %+v", len(got), len(want), got)
		}
	}
	for i, w := range want {
		if got[i].Text != w {
			h.t.Errorf("line %d = %q, want %q", i, got[i].Text, w)
		}
	}
	return got
}

// waitCaughtUp waits until the follower has read what is in the file.
func (h *harness) waitCaughtUp() {
	h.t.Helper()
	for {
		select {
		case l := <-h.lines:
			if l.CaughtUp {
				return
			}
		case <-time.After(2 * time.Second):
			h.t.Fatal("never caught up")
		}
	}
}

func TestReadsExistingThenNewLines(t *testing.T) {
	h := start(t, "one\ntwo\n", Options{})
	got := h.expect("one", "two")
	if got[1].Start != 4 || got[1].End != 8 {
		t.Errorf("offsets of line 2 = %d..%d, want 4..8", got[1].Start, got[1].End)
	}
	write(t, h.path, "three\r\nfour", true)
	h.expect("three")
	write(t, h.path, " and more\n", true)
	h.expect("four and more")
}

func TestCaughtUpSentOnce(t *testing.T) {
	h := start(t, "a\n", Options{})
	var marks int
	deadline := time.After(300 * time.Millisecond)
	for {
		select {
		case l := <-h.lines:
			if l.CaughtUp {
				marks++
			}
		case <-deadline:
			if marks != 1 {
				t.Errorf("got %d caught-up markers, want 1", marks)
			}
			return
		}
	}
}

func TestFromEndAndOffset(t *testing.T) {
	h := start(t, "old\n", Options{FromEnd: true})
	h.waitCaughtUp()
	write(t, h.path, "new\n", true)
	h.expect("new")

	h2 := start(t, "skip\nkeep\n", Options{Offset: 5})
	h2.expect("keep")
}

func TestRotationAndTruncation(t *testing.T) {
	h := start(t, "before\n", Options{})
	h.expect("before")

	// Rotate: move the file away and create a new one.
	if err := os.Rename(h.path, h.path+".1"); err != nil {
		t.Fatal(err)
	}
	write(t, h.path, "after rotate\n", false)
	h.expect("after rotate")

	// Truncate in place, then write.
	write(t, h.path, "", false)
	time.Sleep(50 * time.Millisecond)
	write(t, h.path, "after truncate\n", true)
	h.expect("after truncate")
}

func TestWaitsForFile(t *testing.T) {
	h := start(t, "", Options{})
	time.Sleep(30 * time.Millisecond)
	write(t, h.path, "hello\n", false)
	h.expect("hello")
}
