// Package tail follows a log file as it grows, like "tail -F": it keeps
// reading new lines, and starts over when the file is truncated or
// replaced (log rotation). It polls instead of using OS file events, so
// it works the same on macOS and Linux with no dependencies.
package tail

import (
	"bufio"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"time"
)

// Line is one line read from the file, without its line ending.
type Line struct {
	Text string
	// Start and End are byte offsets of the line in the file; End is
	// where the next line starts.
	Start, End int64
	// CaughtUp is set on a single empty Line sent the first time the
	// follower reaches the end of the file. Text is empty on it.
	CaughtUp bool
}

// Options controls where reading starts.
type Options struct {
	// Offset resumes at this byte offset, if the file is at least this
	// long. Zero means no saved position.
	Offset int64
	// FromEnd skips what is already in the file when there is no saved
	// position. By default the whole file is read first.
	FromEnd bool
	// Poll is how often to check for new data. Zero means 250ms.
	Poll time.Duration
	// MaxLineBytes cuts longer lines. Zero means 1 MiB.
	MaxLineBytes int
}

// Follow sends lines from path to out until ctx is done. If the file
// does not exist yet, it waits for it to appear.
func Follow(ctx context.Context, path string, opt Options, out chan<- Line) error {
	if opt.Poll <= 0 {
		opt.Poll = 250 * time.Millisecond
	}
	if opt.MaxLineBytes <= 0 {
		opt.MaxLineBytes = 1 << 20
	}
	f := &follower{path: path, opt: opt, out: out}
	defer f.close()
	return f.run(ctx)
}

type follower struct {
	path     string
	opt      Options
	out      chan<- Line
	file     *os.File
	info     os.FileInfo
	r        *bufio.Reader
	offset   int64 // end of the last complete line sent
	partial  []byte
	caughtUp bool
}

func (f *follower) close() {
	if f.file != nil {
		f.file.Close()
	}
}

func (f *follower) run(ctx context.Context) error {
	first := true
	for {
		if f.file == nil {
			ok, err := f.open(first)
			if err != nil {
				return err
			}
			if !ok {
				// Nothing there yet, so nothing to catch up on.
				if !f.caughtUp {
					f.caughtUp = true
					if !f.send(ctx, Line{CaughtUp: true}) {
						return nil
					}
				}
				if err := f.sleep(ctx); err != nil {
					return nil
				}
				continue
			}
			first = false
		}

		readAny, err := f.readLines(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if readAny {
			continue
		}
		if !f.caughtUp {
			f.caughtUp = true
			if !f.send(ctx, Line{CaughtUp: true, Start: f.offset, End: f.offset}) {
				return nil
			}
		}
		if err := f.sleep(ctx); err != nil {
			return nil
		}
		if err := f.checkRotation(ctx); err != nil {
			return err
		}
	}
}

// open opens the file and seeks to the starting position. It reports
// false when the file does not exist yet.
func (f *follower) open(first bool) (bool, error) {
	file, err := os.Open(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return false, err
	}
	start := int64(0)
	if first {
		switch {
		case f.opt.Offset > 0 && f.opt.Offset <= info.Size():
			start = f.opt.Offset
		case f.opt.Offset == 0 && f.opt.FromEnd:
			start = info.Size()
		}
	}
	if _, err := file.Seek(start, io.SeekStart); err != nil {
		file.Close()
		return false, err
	}
	f.file, f.info, f.offset, f.partial = file, info, start, f.partial[:0]
	f.r = bufio.NewReaderSize(file, 64*1024)
	return true, nil
}

// readLines sends every complete line available now. It reports whether
// it read anything.
func (f *follower) readLines(ctx context.Context) (bool, error) {
	readAny := false
	for {
		chunk, err := f.r.ReadSlice('\n')
		if len(chunk) > 0 {
			readAny = true
			f.partial = append(f.partial, chunk...)
		}
		switch {
		case err == nil:
			if !f.emit(ctx, len(f.partial)) {
				return readAny, ctx.Err()
			}
		case errors.Is(err, bufio.ErrBufferFull):
			if len(f.partial) >= f.opt.MaxLineBytes {
				// Too long: send what we have as one line, skip the rest.
				if !f.emit(ctx, len(f.partial)) {
					return readAny, ctx.Err()
				}
			}
		case errors.Is(err, io.EOF):
			return readAny, nil
		default:
			return readAny, err
		}
	}
}

// emit sends the first n bytes of partial as a line.
func (f *follower) emit(ctx context.Context, n int) bool {
	raw := f.partial[:n]
	text := raw
	if len(text) > 0 && text[len(text)-1] == '\n' {
		text = text[:len(text)-1]
	}
	if len(text) > 0 && text[len(text)-1] == '\r' {
		text = text[:len(text)-1]
	}
	if len(text) > f.opt.MaxLineBytes {
		text = text[:f.opt.MaxLineBytes]
	}
	line := Line{Text: string(text), Start: f.offset, End: f.offset + int64(n)}
	f.offset = line.End
	f.partial = f.partial[:0]
	return f.send(ctx, line)
}

func (f *follower) send(ctx context.Context, l Line) bool {
	select {
	case f.out <- l:
		return true
	case <-ctx.Done():
		return false
	}
}

// checkRotation reopens the file when it was replaced or truncated.
func (f *follower) checkRotation(ctx context.Context) error {
	info, err := os.Stat(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // rotated away; keep the old file until a new one appears
	}
	if err != nil {
		return err
	}
	if !os.SameFile(info, f.info) {
		// Replaced: finish the old file, then start the new one from the top.
		if _, err := f.readLines(ctx); err != nil {
			return err
		}
		if len(f.partial) > 0 && !f.emit(ctx, len(f.partial)) {
			return nil
		}
		f.close()
		f.file = nil
		_, err := f.open(false)
		return err
	}
	if info.Size() < f.offset+int64(len(f.partial)) {
		// Truncated: read again from the top.
		if _, err := f.file.Seek(0, io.SeekStart); err != nil {
			return err
		}
		f.r.Reset(f.file)
		f.offset, f.partial = 0, f.partial[:0]
	}
	f.info = info
	return nil
}

func (f *follower) sleep(ctx context.Context) error {
	t := time.NewTimer(f.opt.Poll)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
