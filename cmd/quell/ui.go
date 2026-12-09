package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/garimatanejaa/quell/internal/store"
	"github.com/garimatanejaa/quell/internal/ui"
	"github.com/garimatanejaa/quell/internal/watch"
)

// runUI serves the web page from the database, importing any files or
// folders given first.
func runUI(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("ui", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dbPath := fs.String("db-path", store.DefaultPath, "database written by quell watch or quell import")
	addr := fs.String("addr", "127.0.0.1:7777", "address to listen on (keep it on localhost: logs can hold anything)")
	since := sinceFlag(fs)
	follow := fs.Duration("follow", 0, "keep reading new files from the paths given this often, such as 1m")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: quell ui [flags] [file, folder or s3://bucket/prefix ...]")
		fmt.Fprintln(stderr, "Serves a local web page with patterns, errors, noise and traces from the database.")
		fmt.Fprintln(stderr, "Files or folders given are imported first. Run quell watch alongside it to see new lines.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	st, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	from, err := parseSince(*since)
	if err != nil {
		return err
	}
	opt := watch.ImportOptions{Paths: fs.Args(), Store: st, Out: stderr, Since: from}
	if fs.NArg() > 0 {
		res, err := watch.Import(ctx, opt)
		if err != nil {
			return err
		}
		fmt.Fprintf(stderr, "quell: imported %s records\n", commas(res.Read))
		if *follow > 0 {
			go followImports(ctx, opt, *follow, stderr)
		}
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: ui.Handler(st), ReadHeaderTimeout: 10 * time.Second}
	url := "http://" + ln.Addr().String()
	if host, port, err := net.SplitHostPort(ln.Addr().String()); err == nil && (host == "127.0.0.1" || host == "::1") {
		url = "http://localhost:" + port
	}
	fmt.Fprintf(stdout, "quell ui: %s (Ctrl-C to stop)\n", url)
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(shut)
	}()
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
