// Package watch follows log files, groups their lines into patterns as
// they arrive, and saves everything to the store.
package watch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sync"
	"time"

	"github.com/garimatanejaa/quell/internal/drain"
	"github.com/garimatanejaa/quell/internal/ingest"
	"github.com/garimatanejaa/quell/internal/mask"
	"github.com/garimatanejaa/quell/internal/patterns"
	"github.com/garimatanejaa/quell/internal/store"
	"github.com/garimatanejaa/quell/internal/tail"
)

// Store is what a watch needs to save to; *store.Store implements it.
type Store interface {
	Patterns(ctx context.Context) ([]patterns.Pattern, error)
	Positions(ctx context.Context) (map[string]store.Position, error)
	Prune(ctx context.Context, before time.Time) (int64, error)
	PruneEach(ctx context.Context, keep int) (int64, error)
	Save(ctx context.Context, b store.Batch) error
}

var _ Store = (*store.Store)(nil)

// Options configures a watch.
type Options struct {
	Paths []string
	Store Store
	// Out gets a line for each new pattern once a file has been read up
	// to its current end. Nil means no output.
	Out io.Writer
	// FromEnd skips what is already in files Quell has never read.
	FromEnd bool
	// Keep is how long raw lines are kept. Zero means 7 days.
	Keep time.Duration
	// KeepLines caps the raw lines kept per service, newest first. Zero
	// means DefaultKeepLines.
	KeepLines int
	// SaveEvery is how often changes are written. Zero means 1 second.
	SaveEvery time.Duration
	// IdleFlush is how long a file must be quiet before a held record
	// (one that might still get stack-trace lines) is counted. Zero
	// means 500ms.
	IdleFlush time.Duration
	// Poll is how often files are checked for new data. Zero means 250ms.
	Poll time.Duration
}

// DefaultKeepLines is how many raw lines per service are kept by default.
const DefaultKeepLines = 200_000

// pruneEvery is how many saves pass between trims to KeepLines.
const pruneEvery = 60

// Result summarizes a finished watch.
type Result struct {
	Analyzer *patterns.Analyzer
	// Read is the number of records read in this run.
	Read int
	// Files is how many files or objects Import read (not skipped).
	Files int
}

type fileLine struct {
	src *source
	tail.Line
}

// source is the per-file state. Only the Run goroutine touches it.
type source struct {
	path     string
	joiner   *ingest.Joiner
	lastLine time.Time
	// committed is how far every record has been counted; it is what
	// gets saved, so a restart never counts a line twice or skips one.
	committed store.Position
	// pushStart is where the line being pushed begins, while pushing.
	pushStart store.Position
	pushing   bool
	end       int64 // end of the last line pushed
	caughtUp  bool
	read      int
}

// Run watches until ctx is done, then saves and returns.
func Run(ctx context.Context, opt Options) (*Result, error) {
	if len(opt.Paths) == 0 {
		return nil, errors.New("no files to watch")
	}
	if opt.Keep <= 0 {
		opt.Keep = 7 * 24 * time.Hour
	}
	if opt.SaveEvery <= 0 {
		opt.SaveEvery = time.Second
	}
	if opt.IdleFlush <= 0 {
		opt.IdleFlush = 500 * time.Millisecond
	}
	if opt.KeepLines <= 0 {
		opt.KeepLines = DefaultKeepLines
	}

	a := patterns.New(drain.DefaultConfig())
	saved, err := opt.Store.Patterns(ctx)
	if err != nil {
		return nil, fmt.Errorf("loading patterns: %w", err)
	}
	for _, p := range saved {
		a.Restore(p)
	}
	positions, err := opt.Store.Positions(ctx)
	if err != nil {
		return nil, fmt.Errorf("loading read positions: %w", err)
	}
	if _, err := opt.Store.Prune(ctx, time.Now().Add(-opt.Keep)); err != nil {
		return nil, fmt.Errorf("pruning old lines: %w", err)
	}
	if _, err := opt.Store.PruneEach(ctx, opt.KeepLines); err != nil {
		return nil, fmt.Errorf("pruning old lines: %w", err)
	}

	w := &watcher{opt: opt, a: a, dirty: map[int]*patterns.Pattern{}}

	// Followers run until stopFollowing; their lines meet in one channel
	// so a single goroutine owns all the state.
	followCtx, stopFollowing := context.WithCancel(context.Background())
	defer stopFollowing()
	lines := make(chan fileLine, 4096)
	errs := make(chan error, len(opt.Paths))
	var wg sync.WaitGroup
	for _, p := range opt.Paths {
		abs, err := filepath.Abs(p)
		if err != nil {
			return nil, err
		}
		if w.find(abs) != nil {
			continue
		}
		pos := positions[abs]
		src := &source{path: abs, committed: pos, end: pos.Offset}
		src.joiner = ingest.NewJoiner(func(r ingest.Record) { w.record(src, r) })
		src.joiner.SkipLines(pos.Line)
		w.sources = append(w.sources, src)

		ch := make(chan tail.Line, 1024)
		wg.Add(2)
		go func() {
			defer wg.Done()
			defer close(ch)
			err := tail.Follow(followCtx, abs, tail.Options{Offset: pos.Offset, FromEnd: opt.FromEnd, Poll: opt.Poll}, ch)
			if err != nil {
				errs <- fmt.Errorf("%s: %w", abs, err)
			}
		}()
		go func() {
			defer wg.Done()
			for l := range ch {
				lines <- fileLine{src, l}
			}
		}()
	}
	followersDone := make(chan struct{})
	go func() { wg.Wait(); close(followersDone) }()

	ticker := time.NewTicker(minDur(opt.SaveEvery, opt.IdleFlush) / 2)
	defer ticker.Stop()
	lastSave := time.Now()
	saves := 0
	var runErr error

loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case err := <-errs:
			runErr = err
			break loop
		case l := <-lines:
			w.line(l)
		case now := <-ticker.C:
			for _, s := range w.sources {
				if s.joiner.Pending() && now.Sub(s.lastLine) >= opt.IdleFlush {
					w.flush(s)
				}
			}
			if now.Sub(lastSave) >= opt.SaveEvery {
				if err := w.save(); err != nil {
					runErr = err
					break loop
				}
				lastSave = now
				if saves++; saves%pruneEvery == 0 {
					if _, err := opt.Store.PruneEach(ctx, opt.KeepLines); err != nil {
						runErr = err
						break loop
					}
				}
			}
		}
	}

	// Stop the followers, but count every line they already read.
	stopFollowing()
	for done := false; !done; {
		select {
		case l := <-lines:
			w.line(l)
		case <-followersDone:
			done = true
		}
	}
	for drained := false; !drained; {
		select {
		case l := <-lines:
			w.line(l)
		default:
			drained = true
		}
	}
	for _, s := range w.sources {
		w.flush(s)
	}
	if err := w.save(); err != nil && runErr == nil {
		runErr = err
	}
	return &Result{Analyzer: a, Read: w.read}, runErr
}

type watcher struct {
	opt     Options
	a       *patterns.Analyzer
	sources []*source
	dirty   map[int]*patterns.Pattern
	pending []store.Line
	read    int
}

func (w *watcher) find(path string) *source {
	for _, s := range w.sources {
		if s.path == path {
			return s
		}
	}
	return nil
}

func (w *watcher) line(l fileLine) {
	s := l.src
	if l.CaughtUp {
		if !s.caughtUp {
			w.flush(s)
			s.caughtUp = true
			if w.opt.Out != nil {
				fmt.Fprintf(w.opt.Out, "watching %s (%s records read, %d patterns so far)\n",
					s.path, commas(s.read), len(w.a.Patterns()))
			}
		}
		return
	}
	if l.Start < s.end {
		// The file was truncated or replaced, so positions start over.
		w.flush(s)
		s.joiner = ingest.NewJoiner(func(r ingest.Record) { w.record(s, r) })
		s.committed = store.Position{Offset: l.Start}
	}
	s.lastLine = time.Now()
	s.pushStart = store.Position{Offset: l.Start, Line: s.joiner.Lines()}
	s.pushing = true
	s.joiner.Push(l.Text)
	s.pushing = false
	s.end = l.End
}

// flush counts a held record, if any, and marks the file read to the end
// of the last line pushed.
func (w *watcher) flush(s *source) {
	s.joiner.Flush()
	s.committed = store.Position{Offset: s.end, Line: s.joiner.Lines()}
}

// record handles one finished record from a file.
func (w *watcher) record(s *source, r ingest.Record) {
	if s.pushing {
		// Emitted because the line being pushed starts a new record, so
		// everything before that line is counted.
		s.committed = s.pushStart
	}
	r.Source = s.path
	seen := w.a.When(r)
	p, isNew := w.a.Observe(r)
	w.read++
	s.read++
	w.dirty[p.ID] = p
	w.pending = append(w.pending, store.Line{PatternID: p.ID, Seen: seen, Source: s.path, Line: r.Line, Raw: mask.Secrets(r.Raw),
		Service: r.Service, TraceID: r.TraceID})
	if isNew && s.caughtUp && w.opt.Out != nil {
		marker := " "
		if p.IsError {
			marker = "!"
		}
		level := p.Level
		if level == "" {
			level = "-"
		}
		fmt.Fprintf(w.opt.Out, "%s %s new  %-5s  %s  (%s:%d)\n", marker, p.FirstSeen.Format("15:04:05"),
			level, p.Template, filepath.Base(s.path), r.Line)
	}
}

func (w *watcher) save() error {
	b := store.Batch{Lines: w.pending, Positions: map[string]store.Position{}}
	for _, p := range w.dirty {
		b.Patterns = append(b.Patterns, w.a.Snapshot(p))
	}
	for _, s := range w.sources {
		b.Positions[s.path] = s.committed
	}
	// Saving must finish even while shutting down.
	if err := w.opt.Store.Save(context.Background(), b); err != nil {
		return fmt.Errorf("saving: %w", err)
	}
	w.pending = w.pending[:0]
	clear(w.dirty)
	return nil
}

func minDur(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func commas(n int) string {
	s := fmt.Sprint(n)
	var out []byte
	for i := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, s[i])
	}
	return string(out)
}
