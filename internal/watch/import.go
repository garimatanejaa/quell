package watch

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/garimatanejaa/quell/internal/drain"
	"github.com/garimatanejaa/quell/internal/ingest"
	"github.com/garimatanejaa/quell/internal/mask"
	"github.com/garimatanejaa/quell/internal/patterns"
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
	files, err := ingest.Expand(opt.Paths)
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
	save := func(pos map[string]store.Position) error {
		b := store.Batch{Positions: pos}
		ps := a.AddAll(recs)
		for i, r := range recs {
			p := ps[i]
			dirty[p.ID] = p
			b.Lines = append(b.Lines, store.Line{PatternID: p.ID, Seen: a.When(r), Source: r.Source, Line: r.Line,
				Raw: mask.Secrets(r.Raw), Service: r.Service, TraceID: r.TraceID})
		}
		for _, p := range dirty {
			b.Patterns = append(b.Patterns, a.Snapshot(p))
		}
		res.Read += len(recs)
		recs = recs[:0]
		clear(dirty)
		return opt.Store.Save(context.Background(), b)
	}

	for _, name := range files {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if name == "-" {
			return res, fmt.Errorf("import reads files and folders, not standard input")
		}
		abs, err := filepath.Abs(name)
		if err != nil {
			return res, err
		}
		info, err := os.Stat(abs)
		if err != nil {
			return res, err
		}
		if pos, ok := done[abs]; ok && pos.Offset == info.Size() {
			if opt.Out != nil {
				fmt.Fprintf(opt.Out, "skipped %s (already imported)\n", name)
			}
			continue
		}
		rc, err := ingest.Open(abs)
		if err != nil {
			return res, fmt.Errorf("%s: %w", name, err)
		}
		before := res.Read + len(recs)
		lines := 0
		var readErr error
		j := ingest.NewJoiner(func(r ingest.Record) {
			r.Source = abs
			recs = append(recs, r)
			if len(recs) >= importBatch && readErr == nil {
				readErr = save(nil)
			}
		})
		err = ingest.ReadJoiner(rc, j)
		lines = j.Lines()
		rc.Close()
		if err == nil {
			err = readErr
		}
		if err != nil {
			return res, fmt.Errorf("%s: %w", name, err)
		}
		// The file counts as imported once its last records are saved.
		if err := save(map[string]store.Position{abs: {Offset: info.Size(), Line: lines}}); err != nil {
			return res, err
		}
		if opt.Out != nil {
			fmt.Fprintf(opt.Out, "read %s: %s records\n", name, commas(res.Read-before))
		}
	}
	if _, err := opt.Store.PruneEach(ctx, opt.KeepLines); err != nil {
		return res, fmt.Errorf("pruning old lines: %w", err)
	}
	return res, nil
}
