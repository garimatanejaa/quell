package watch

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/garimatanejaa/quell/internal/drain"
	"github.com/garimatanejaa/quell/internal/ingest"
	"github.com/garimatanejaa/quell/internal/mask"
	"github.com/garimatanejaa/quell/internal/patterns"
	"github.com/garimatanejaa/quell/internal/s3src"
	"github.com/garimatanejaa/quell/internal/store"
)

// ImportOptions configures an import.
type ImportOptions struct {
	// Paths are files and folders to read once, such as S3 or CloudWatch
	// exports. Gzipped files are unpacked.
	Paths []string
	Store Store
	// Out gets one line per file read. Nil means no output.
	Out io.Writer
	// KeepLines caps the raw lines kept per service. Zero means
	// DefaultKeepLines.
	KeepLines int
	// Since limits s3:// paths to objects written at or after it.
	Since time.Time
}

// importBatch is how many records are grouped and saved at once.
const importBatch = 20_000

// Import reads finished log files into the store, adding to what is
// there, so the MCP tools can answer from them. A file already imported
// (same path, same size) is skipped, so importing a growing folder of
// exports again only reads the new files.
func Import(ctx context.Context, opt ImportOptions) (*Result, error) {
	if opt.KeepLines <= 0 {
		opt.KeepLines = DefaultKeepLines
	}
	var local, remote []string
	for _, p := range opt.Paths {
		if s3src.IsURL(p) {
			remote = append(remote, p)
		} else {
			local = append(local, p)
		}
	}
	files, err := ingest.Expand(local)
	if err != nil {
		return nil, err
	}
	a := patterns.New(drain.DefaultConfig())
	saved, err := opt.Store.Patterns(ctx)
	if err != nil {
		return nil, fmt.Errorf("loading patterns: %w", err)
	}
	for _, p := range saved {
		a.Restore(p)
	}
	done, err := opt.Store.Positions(ctx)
	if err != nil {
		return nil, fmt.Errorf("loading read positions: %w", err)
	}

	res := &Result{Analyzer: a}
	dirty := map[int]*patterns.Pattern{}
	var recs []ingest.Record
	// Raw lines wait in keep and are written at the end, so lines the
	// prune would delete are never written.
	keep := newKeeper(opt.KeepLines, func(ls []store.Line) error {
		for i := range ls {
			ls[i].Raw = mask.Secrets(ls[i].Raw)
		}
		return opt.Store.Save(context.Background(), store.Batch{Lines: ls})
	})
	save := func(pos map[string]store.Position) error {
		b := store.Batch{Positions: pos}
		ps := a.AddAll(recs)
		for i, r := range recs {
			p := ps[i]
			dirty[p.ID] = p
			if err := keep.add(store.Line{PatternID: p.ID, Seen: a.When(r), Source: r.Source, Line: r.Line,
				Raw: r.Raw, Service: r.Service, TraceID: r.TraceID}); err != nil {
				return err
			}
		}
		for _, p := range dirty {
			b.Patterns = append(b.Patterns, a.Snapshot(p))
		}
		res.Read += len(recs)
		recs = recs[:0]
		clear(dirty)
		return opt.Store.Save(context.Background(), b)
	}

	// readOne imports one file or object, unless it was imported before
	// at the same size.
	readOne := func(name, key string, size int64, open func() (io.ReadCloser, error)) error {
		if pos, ok := done[key]; ok && pos.Offset == size {
			if opt.Out != nil && !s3src.IsURL(key) {
				fmt.Fprintf(opt.Out, "skipped %s (already imported)\n", name)
			}
			return nil
		}
		rc, err := open()
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		before := res.Read + len(recs)
		var readErr error
		j := ingest.NewJoiner(func(r ingest.Record) {
			r.Source = key
			recs = append(recs, r)
			if len(recs) >= importBatch && readErr == nil {
				readErr = save(nil)
			}
		})
		err = ingest.ReadJoiner(rc, j)
		rc.Close()
		if err == nil {
			err = readErr
		}
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		// It counts as imported once its last records are saved.
		if err := save(map[string]store.Position{key: {Offset: size, Line: j.Lines()}}); err != nil {
			return err
		}
		done[key] = store.Position{Offset: size, Line: j.Lines()}
		res.Files++
		if opt.Out != nil {
			fmt.Fprintf(opt.Out, "read %s: %s records\n", name, commas(res.Read-before))
		}
		return nil
	}

	err = readAll(ctx, remote, files, done, opt, readOne)
	// Write the lines of what was read, also when reading stopped early:
	// the patterns and read positions saved so far count those lines.
	if werr := keep.write(); err == nil {
		err = werr
	}
	if err != nil {
		return res, err
	}
	if _, err := opt.Store.PruneEach(ctx, opt.KeepLines); err != nil {
		return res, fmt.Errorf("pruning old lines: %w", err)
	}
	return res, nil
}

// readAll calls readOne for every new S3 object and every file.
func readAll(ctx context.Context, remote, files []string, done map[string]store.Position, opt ImportOptions,
	readOne func(name, key string, size int64, open func() (io.ReadCloser, error)) error) error {
	for _, url := range remote {
		objs, err := s3src.List(ctx, url, opt.Since)
		if err != nil {
			return err
		}
		var todo []s3src.Object
		for _, o := range objs {
			if pos, ok := done[o.URL()]; !ok || pos.Offset != o.Size {
				todo = append(todo, o)
			}
		}
		if opt.Out != nil && len(objs) > 0 {
			fmt.Fprintf(opt.Out, "%s: %d objects, %d new\n", url, len(objs), len(todo))
		}
		err = s3src.Fetch(ctx, todo, 8, func(o s3src.Object, data []byte) error {
			return readOne(o.Key, o.URL(), o.Size, func() (io.ReadCloser, error) { return ingest.Unpack(s3src.Reader(data)) })
		})
		if err != nil {
			return err
		}
	}
	for _, name := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == "-" {
			return fmt.Errorf("import reads files, folders and s3:// paths, not standard input")
		}
		abs, err := filepath.Abs(name)
		if err != nil {
			return err
		}
		info, err := os.Stat(abs)
		if err != nil {
			return err
		}
		if err := readOne(name, abs, info.Size(), func() (io.ReadCloser, error) { return ingest.Open(abs) }); err != nil {
			return err
		}
	}
	return nil
}
