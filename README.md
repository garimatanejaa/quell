# Quell

Quell turns noisy logs into a short list of patterns that you and your coding agents can actually debug with.

AI coding tools add log lines everywhere: "Entering function…", "Got response: {…}", debug prints nobody removes. When something breaks, `grep` returns thousands of those around the few lines that matter, and an agent like Claude Code burns its context reading them. Quell groups lines that are the same message with different values, so 50,000 lines become a few dozen patterns and the rare errors stand out.

```console
$ quell patterns --errors app.log
quell: 1,804 lines → 10 patterns (180× smaller)

  COUNT   SHARE  LEVEL  PATTERN
!     3    0.2%  ERROR  Payment timeout for order <num> after <num>ms

$ quell patterns -n 4 app.log
quell: 1,804 lines → 10 patterns (180× smaller)

  COUNT   SHARE  LEVEL  PATTERN
    648   35.9%  DEBUG  Entering function getUser with id <num>
    363   20.1%  INFO   Fetching user <num> from cache
    253   14.0%  DEBUG  Got response: {"id": <num>, "status": "ok", "items": <num>}
    189   10.5%  INFO   GET /api/v1/users/<num>/orders <num> <num>ms
```

## Status

Early development. Working today:

- `quell patterns`: reads files or stdin, joins stack traces (Java, Python, Go, Node), reads plain text and JSON lines (including Kubernetes and Spring/logback formats), masks secrets, and groups lines into patterns with the [Drain](https://jiemingzhu.github.io/pub/pjhe_icws2017.pdf) algorithm.
- `quell watch`: follows log files as they grow (and across log rotation), prints new patterns as they appear, and saves patterns and recent raw lines to `.quell/quell.db`. Stop and start it any time: it picks up where it left off without counting a line twice.
- **Many services.** Each line gets a service name from its fields (`service`, `app`, `deployment_name`, Kubernetes labels, pod or container names, Fluent Bit tags), and each service's lines are grouped apart. `patterns`, `noise` and `fix` take `--service` to look at one, and so do the MCP tools. `quell fix` picks the service named like your repository's folder.
- **Straight from S3.** Every command that reads logs takes `s3://bucket/prefix`, so there is nothing to download: Quell lists the objects, reads several at a time and unpacks them in memory. `--since 1h` keeps only the objects written in the last hour, and `--follow 1m` (on `import` and `ui`) keeps reading new ones as they land. It uses the AWS CLI, signed in however you normally are (`aws sso login`, `AWS_PROFILE`, a role), so Quell holds no AWS keys.
- `quell import`: reads finished logs into the database, such as a folder of S3 or CloudWatch exports. Gzipped files are unpacked (by content, whatever their names). Importing the same folder again only reads new files. `patterns`, `noise` and `fix` read folders and `.gz` files directly too.
- `quell ui`: a local web page with the same views for a person: patterns with their values and latest lines, errors, noise per service, a trace view that follows one request across services, and search. It reads what `quell watch` or `quell import` saved, refreshes live if you like, and only answers on localhost.
- `quell mcp`: an MCP server, so Claude Code and Codex can ask Quell about your logs instead of reading raw files: "what errors are there?", "what's new since the deploy?", "show me every line for request abc123", "follow trace 11f0… through every service".
- `quell noise`: finds log lines worth removing (the same event logged twice, lines written in a loop many times per request, high-volume lines, fields that never change), estimates the lines each change saves, and with `--repo` points at the line of code that writes each one. A high-volume line that records something per event (an ID, an amount) gets a "log 1 in N" suggestion instead, so you keep examples to debug with. Lines with any warning or error among them are never flagged. With several services it judges each on its own lines, gives totals per service, and finds the same event logged by both a caller and the service it called.
- `quell check`: catches noisy logging before it ships. Save the log patterns of a known-good run (your test output on main) to `quell-baseline.json` and commit it; in CI, `quell check` fails a pull request whose test output has a new line written more than 20 times, a new line that repeats the one before it or loops within a request, or a known line now written twice as often (and more than 20 extra times). Inside GitHub Actions it annotates the line of code that writes each one. New warnings and errors aren't judged, and `go test`'s own lines (`=== RUN`, `--- PASS`) are skipped.
- `quell fix`: changes that code. It deletes a log statement that repeats the one before it, lowers a line written in a loop to DEBUG, and with `--demote` lowers high-volume lines too. Fields that never change are listed for you to review. It prints a diff by default; `--branch` commits each change on a new git branch, and `--pr` also opens a pull request through the GitHub CLI. Works with Java/Kotlin (SLF4J, Log4j2, Lombok), Python `logging`, Go (slog, zap, zerolog, logrus), JavaScript (console, winston, pino) and Rust (`tracing`, `log`). With `--repos <folder>` it fixes every service at once, each in its own checkout, and `--clone <url>` fetches only the repositories that need a change. A duplicate that says something the kept line doesn't is listed for review instead of deleted. `--check "<command>"` runs your build or tests on the branch and drops any change that breaks them.

## Results on real logs

Production exports from Spring Boot services on Kubernetes (JSON lines shipped by Fluent Bit, gzipped). Token counts are estimates at about 4 characters per token.

| | Run 1: bookings service, 26 min (Dec 7, 2026) | Run 2: hubs and slots service, 52 min (Dec 9, 2026) | Run 3: bookings service, 1 hour read straight from S3 (Dec 9, 2026) |
|---|---|---|---|
| Lines | 4,587 (two services) | 105,218 | 469,763 |
| Raw exports, unpacked | 5.2 MB, ~1.3M tokens | 122.6 MB, ~30.6M tokens | not measured |
| Just the log messages | 2.0 MB, ~500k tokens | 48.5 MB, ~12.1M tokens | not measured |
| Quell's patterns | 109 patterns, 64 KB, ~16k tokens (81× smaller than the raw exports) | 239 patterns, 80 KB, ~20k tokens (1,540× smaller) | 655 patterns (717× fewer than lines) |
| Time to group them | under a second | 2.4 s on 2 cores | 49 s, including fetching the hour from S3 |
| Lines to cut with no information lost | 1,432 (31%) | 46,933 (45%) | 159,103 (34%) |
| More by moving lines to DEBUG or sampling | 1,193 (26%) | none flagged | 65,412 (14%) |
| Code found for each finding (`--repo`) | 14 of 15 right; the 15th wasn't in the checkout | not run yet | not run yet |
| `quell fix` | 9 changes, 8 right, the diff applied cleanly; the wrong one (a duplicate that carried an extra field) is now listed for review instead | not run yet | not run yet |

What the runs turned up, beyond the totals:

- Run 2's raw logs don't fit in any model's context window; Quell's whole view fits in about a tenth of a 200k-token one, and an agent usually starts from a few thousand tokens of overview or errors.
- Run 2's biggest finding was more than noise: one lookup ran about 21 times per request, and up to 1,764 times in a single request, once per item. That is a performance problem (one call per item where one batch call would do), found by reading the logs' shape.
- Run 3 read an hour of one service straight from S3 with `--since 1h` (no download): 469,763 lines, of which only 21 were errors (20 from one failing downstream call). One per-item line was a fifth of the whole hour, written about 10 times per request.
- Stack traces made Run 2's error patterns long (each kept ~60 framework frames). Trimming them to the application's own frames is next.

## Roadmap

Next: run the head-to-head test in [`bench/`](bench/README.md) (a bug planted in an hour of logs from five services; Claude Code with raw logs versus with Quell: tokens, turns, right cause) and publish the numbers, then run Quell on an hour of real logs from several services.

Later: Docker and OpenTelemetry input, and flagging personal data (such as addresses) written into logs.

## Install

With Homebrew (macOS):

```sh
brew install --cask garimatanejaa/tap/quell
brew upgrade --cask quell        # later, to get the newest release
```

With Go 1.26 or later:

```sh
go install github.com/garimatanejaa/quell/cmd/quell@latest
```

Or download a binary for macOS or Linux (Intel or ARM) from the [releases page](https://github.com/garimatanejaa/quell/releases).

`quell version` prints the version you have.

## Usage

```sh
quell watch logs/app.log                  # follow a file; Ctrl-C to stop
quell watch --from-end logs/app.log       # only lines written from now on
quell patterns --db                       # patterns saved by watch
quell patterns --db --errors              # just the errors
```

Find what to cut, and where in your code:

```sh
quell noise --repo ~/src/my-service app.log   # from a log file
quell noise --db --repo .                      # from what watch saved
```

Then change the code (run it in your service's git checkout):

```sh
quell fix app.log                     # print the diff; nothing changes
quell fix app.log | git apply         # apply it
quell fix --branch app.log            # a new branch, one commit per change
quell fix --pr app.log                # ...then push it and open a pull request (needs gh)
quell fix --demote --pr app.log       # also lower high-volume lines to DEBUG
quell fix --pr --check "go build ./... && go test ./..." app.log   # keep only changes that pass
quell fix --repos ~/src --pr s3-export/                                  # every service, each in ~/src/<service>
quell fix --repos ~/src --clone https://github.com/acme/{service} --pr s3-export/   # clone the ones you don't have
```

`quell fix` only edits a statement it can find in exactly one place, and skips a change it can't make safely (a log call that is the body of an `if` without braces, a logger with no DEBUG level), saying why. Removing a line can leave a variable unused, so build and run your tests before merging.

Stop new noise from coming back: fail CI when a pull request's tests write noisy new lines (see [Catch noisy logs in CI](#catch-noisy-logs-in-ci)):

```sh
go test -v ./... 2>&1 | quell check --update   # on main: save quell-baseline.json, then commit it
go test -v ./... 2>&1 | quell check --repo .   # on a pull request: exit 1 on noisy new lines
```

To group a file or a pipe once, without saving:

```sh
quell patterns app.log                    # top 20 patterns
quell patterns -n 0 app.log               # every pattern
quell patterns --errors app.log           # only patterns that look like errors
quell patterns --samples app.log          # one example line under each pattern
quell patterns --values app.log           # the most common values behind each <num>, <email>, ...
quell patterns --json app.log             # machine-readable output
npm run dev 2>&1 | quell patterns         # read from a pipe
docker logs api 2>&1 | quell patterns     # any container's logs
```

A `!` in the first column marks patterns that look like errors.

`--values` answers "is this one user, or everyone?":

```console
!     5    0.3%  ERROR  payment failed for user <num> order <num>
                        user: 42 (4×), 17 (1×)
                        order: all different (5 values)
```

The MCP tools show the same breakdown for errors, so Claude Code sees it too. With a database saved by an older Quell, the breakdown counts only lines read since you upgraded.

Logs from many services, such as an S3 export of a Kubernetes cluster:

```sh
quell patterns s3-export/                       # every service; a SERVICE column shows whose line it is
quell noise s3-export/                          # findings per service, and caller/callee duplicates
quell noise --service booking-service s3-export/
quell import s3-export/                         # save them for quell mcp (and quell_trace)
quell ui                                        # look at them in the browser: http://localhost:7777
```

Or skip the download and read S3 directly (needs the AWS CLI, signed in). When the bucket keeps logs in date and hour folders, such as `logs/2026-12-09/00/booking-service/`, write the path with `{date}` and `{hour}` (UTC) and Quell lists only the folders `--since` covers:

```sh
quell patterns --since 1h 's3://my-logs/logs/{date}/{hour}/booking-service/'   # the last hour, one service
quell patterns --since 1h 's3://my-logs/logs/{date}/{hour}/'                   # every service
quell patterns --since 1h s3://my-log-bucket/catalyst/            # a plain prefix works too
quell noise --since 1h s3://my-log-bucket/catalyst/
quell ui --since 2h --follow 1m s3://my-log-bucket/catalyst/      # a live page over S3
quell import --since 2h --follow 1m s3://my-log-bucket/catalyst/  # keep quell mcp up to date for Claude Code
```

`quell watch` keeps raw lines for 7 days (`--keep-days` changes it) and at most 200,000 per service (`--keep-lines`), so one chatty service can't push out the others; patterns and their counts are kept until you delete `.quell/`.

## Use it from Claude Code

Install Quell, then add it as an MCP server from your project's folder:

```sh
go install github.com/garimatanejaa/quell/cmd/quell@latest
claude mcp add quell -- "$(go env GOPATH)/bin/quell" mcp
```

Keep `quell watch` running on your logs, or `quell import` an export. Claude Code then gets these read-only tools (each that lists patterns takes an optional `service`):

| Tool | What it answers |
| --- | --- |
| `quell_overview` | Every error pattern, then the largest patterns, with counts |
| `quell_errors` | Error patterns with an example and stack trace, optionally since a time |
| `quell_new_patterns` | Patterns that first appeared since a time, such as a deploy |
| `quell_pattern_lines` | The latest raw lines behind one pattern |
| `quell_search` | Raw lines containing some text, such as a request ID |
| `quell_trace` | Every line of one request (trace ID) from all services, in time order, with the time since it began |
| `quell_noise` | Log lines worth removing, biggest savings first, each with its code location or a code query |
| `quell_match_code` | Given hits from any code-search tool, the exact file and line that writes a pattern |
| `quell_fix_code` | Given hits from any code-search tool, the exact edit that fixes a noise finding, in whichever repository it lives, with a commit message |

Answers are short plain text, so the agent spends tokens on the problem, not on log noise.

**Finding the code behind a pattern.** If the agent also has a code-search MCP server (any code index), Quell needs no setup: `quell_noise` gives each finding a code query, the agent runs it there, and `quell_match_code` turns the hits into an exact file and line (`quell_fix_code` into the edit itself), so the agent can fix noise in any service without Quell checking anything out. Without one, start Quell with a local checkout, `quell mcp --repo <folder>`, and it searches the code itself (no extra model tokens, though a checkout can differ from what's deployed). With neither, the agent has to search repos by hand, which is slower and costs many more tokens; Quell says so in its answer.

## Catch noisy logs in CI

Coding agents add log lines that pass review because each one looks harmless: an "Entering function…" here, a line inside a loop there. `quell check` compares the logs a pull request's tests write with a baseline from your main branch and fails the build when they get noisier.

First save the baseline on main and commit it (any logs work; for Go, `-v` makes passing tests show their logs):

```sh
go test -v ./... 2>&1 | quell check --update        # writes quell-baseline.json
git add quell-baseline.json && git commit -m "Add quell log baseline"
```

Then check every pull request:

```sh
go test -v ./... 2>&1 | quell check --repo .
```

```console
quell check: 40 lines in 2 patterns, against quell-baseline.json (5 lines, 1 pattern).
Skipped 4 lines of test runner output.

FAIL: 1 noisy log line.

1. New line, written 30 times
   INFO   adding item value=<num>
   code: shop.go:8  slog.Info("adding item", "value", it)
   Why: It isn't in the baseline and was written 30 times (the limit for a new line is 20). 75.0% of all lines come from this one pattern.
   Fix: Its fields take only a few different values, so the lines say little one by one: log it at DEBUG.

If these lines should stay, save this run as the baseline and commit it:
  <your test command> | quell check --update
```

When a line is meant to be there (or more tests explain a busier one), run `quell check --update` on the branch and commit the new baseline: the change to `quell-baseline.json` shows in the pull request, so reviewers see the logging change too. A line counts as the same one when Quell would group them, so new values, IDs and timings never fail the check.

In GitHub Actions, save the test output and use the action (Linux and macOS runners). It installs the matching Quell release and adds an annotation at each noisy line of code:

```yaml
# .github/workflows/logs.yml
name: logs
on: pull_request
jobs:
  quell:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v5
      - uses: actions/setup-go@v5
        with:
          go-version-file: go.mod
      - run: go test -v ./... 2>&1 | tee test-output.log
      - uses: garimatanejaa/quell@v0.5.0
        with:
          logs: test-output.log
```

The action takes `baseline` (default `quell-baseline.json`), `repo` (where to look for the code, default `.`), `args` for more flags and `version` to pin a release. Without the action, install Quell any way above and run `quell check --repo . test-output.log`; it exits with status 1 when the check fails.

Flags worth knowing:

```sh
quell check --max-added 50 test-output.log         # allow up to 50 lines from one new line (default 20)
quell check --max-growth 0 test-output.log         # don't check known lines for growth (default: fail at 2× and more than 20 extra lines)
quell check --ignore '^Running migration' test.log # skip patterns matching a regular expression (repeatable)
quell check --json test-output.log                 # machine-readable result
quell check --baseline ci/logs.json test.log       # keep the baseline somewhere else
```

## Your secrets stay out

Quell masks API keys, tokens, passwords, JWTs, cloud keys and card-like numbers before it groups, stores or prints anything. Example lines are masked the same way. Nothing leaves your machine.

## How it works

1. **Read.** Each log event becomes one record: stack-trace lines join the line above them (only from the same service), JSON lines are unpacked to their message, level, service and trace ID. Lines are unpacked and masked on all CPU cores, then grouped in order, so the result is the same as reading them one by one.
2. **Mask.** Secrets, then values (emails, UUIDs, timestamps, IPs, hex IDs, numbers) become placeholders like `<num>`, so `user 42` and `user 97` look the same.
3. **Group.** Each service has its own Drain tree. Drain routes each masked line through a small tree (by length, then first words) and joins it to the most similar pattern. Words that differ become `<*>`.

## Development

```sh
go vet ./... && go test ./...             # checks and tests
go test -run '^$' -bench . -benchmem ./...  # benchmarks
go build -o bin/quell ./cmd/quell         # builds ./bin/quell
```

`testdata/app.log` is a made-up service log with three payment timeouts buried in ~1,800 noisy lines; the CLI tests use it.

## Releasing

Every push and pull request runs the tests on Linux and macOS (`.github/workflows/ci.yml`). To publish a release, tag it:

```sh
git tag v0.2.0 && git push origin v0.2.0
```

`.github/workflows/release.yml` then tests again, builds the binaries with GoReleaser, creates the GitHub release and updates the Homebrew cask. It needs a repository secret `HOMEBREW_TAP_GITHUB_TOKEN`: a fine-grained token with read and write access to the contents of `garimatanejaa/homebrew-tap`.

## License

MIT
