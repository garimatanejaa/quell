# Quell's head-to-head test

Does a coding agent find a real bug faster, and for fewer tokens, with Quell than with raw logs?

`gen` writes an hour of JSON logs from five services (gateway, orders, payments, inventory, notifications), about 580,000 lines and 150 MB, as a folder of gzipped per-minute exports, the shape S3 and CloudWatch exports have. One bug is planted in the noise:

- At 10:40 inventory version 2.3.1 starts. From then on it serves a stale cached reservation (and price) for SKU-7731 at warehouse BLR-2, logged as a WARN.
- Orders containing that item fail: payments rejects the charge (amount mismatch), orders logs `AMOUNT_MISMATCH`, and the gateway returns 502.
- Two red herrings: a recurring SMTP error in notifications, and rare payment-gateway timeouts.

`answer.json` lists what a correct diagnosis must name (inventory, SKU-7731) and should name (BLR-2, cache, 2.3.1).

`run.sh` gives Claude Code the same task twice per run, with only shell tools on the raw files, then with only Quell's MCP tools on the same logs (`quell import`), and records each answer's tokens, turns, cost, time and whether it names the cause.

```sh
go install ./cmd/quell          # the quell under test
bench/run.sh /tmp/quell-bench 3 # 3 runs of each arm; billed to your Claude account
```

The table is written to `/tmp/quell-bench/results.md`, the answers to `runs/`.

## Quell alone on these logs

On a 2-core Linux VM (numbers will vary):

| | |
|---|---|
| Lines | 581,602 (150 MB uncompressed, 7.5 MB gzipped) |
| `quell patterns logs/` | 28 patterns, 4.5 s |
| Error and warning patterns | 5: the planted WARN (758×, all `SKU-7731`, all `BLR-2`), its two symptoms (743× each), and the two red herrings |
| `quell noise logs/` | 10% cut with no information lost (two duplicate pairs), 79% more by moving per-item lines to DEBUG |

`quell patterns --values` shows the cause in one screen: the WARN's breakdown names one SKU and one warehouse for all 758 lines, and `starting inventory version=2.3.1` appears once, at 10:40.
