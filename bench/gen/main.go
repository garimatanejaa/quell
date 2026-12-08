// Command gen writes the logs for Quell's head-to-head test: an hour of
// JSON logs from five services, as a folder of gzipped exports (the shape
// S3 and CloudWatch exports have), with one real bug planted in the noise.
//
// The bug: at 10:40 a new version of inventory starts serving stale
// reservations for one SKU from its cache. Orders for that SKU then fail
// in payments with an amount mismatch, and orders logs the failure. The
// symptom shows in orders and payments; the cause is a WARN in inventory
// after its deploy. answer.json says what a correct diagnosis names.
//
//	go run ./bench/gen -out /tmp/quell-bench
package main

import (
	"compress/gzip"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"time"
)

type line struct {
	t       time.Time
	service string
	level   string
	msg     string
	trace   string
}

func main() {
	out := flag.String("out", "quell-bench", "folder to write")
	rps := flag.Float64("rps", 8, "requests per second")
	minutes := flag.Int("minutes", 60, "how long the logs cover")
	seed := flag.Int64("seed", 1, "random seed")
	flag.Parse()

	rng := rand.New(rand.NewSource(*seed))
	start := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	deploy := start.Add(40 * time.Minute)
	var lines []line
	add := func(t time.Time, svc, lvl, trace, format string, a ...any) {
		lines = append(lines, line{t, svc, lvl, fmt.Sprintf(format, a...), trace})
	}

	// Background noise every service makes on its own.
	for s := 0; s < *minutes*60; s += 5 {
		t := start.Add(time.Duration(s) * time.Second)
		for _, svc := range []string{"gateway", "orders", "payments", "inventory", "notifications"} {
			add(t, svc, "INFO", "", "health check ok status=UP region=ap-south-1")
		}
		add(t.Add(time.Second), "notifications", "INFO", "", "polling outbox: 0 messages")
		add(t.Add(2*time.Second), "inventory", "INFO", "", "cache stats hits=%d misses=%d size=%d", rng.Intn(5000), rng.Intn(300), 20000+rng.Intn(500))
	}
	add(start.Add(39*time.Minute+50*time.Second), "inventory", "INFO", "", "shutting down inventory version=2.3.0")
	add(deploy, "inventory", "INFO", "", "starting inventory version=2.3.1 cache=reservation-cache ttl=30m")

	skus := []string{"SKU-1042", "SKU-2210", "SKU-3377", "SKU-4519", "SKU-5005", "SKU-6120", "SKU-7731", "SKU-8890"}
	warehouses := []string{"BLR-1", "BLR-2", "DEL-1", "BOM-1"}
	n := int(*rps * float64(*minutes) * 60)
	failed := 0
	for i := 0; i < n; i++ {
		t := start.Add(time.Duration(rng.Int63n(int64(*minutes) * int64(time.Minute))))
		trace := fmt.Sprintf("%032x", rng.Uint64()<<1|uint64(i))
		order := 100000 + i
		user := 1 + rng.Intn(5000)
		ms := func(lo, hi int) time.Duration { return time.Duration(lo+rng.Intn(hi-lo)) * time.Millisecond }

		t = t.Add(ms(0, 3))
		add(t, "gateway", "INFO", trace, "POST /api/v2/orders user=%d", user)
		add(t, "gateway", "INFO", trace, "routing request to orders-service path=/orders")
		t = t.Add(ms(2, 6))
		add(t, "orders", "INFO", trace, "Creating order %d for user %d", order, user)
		add(t, "orders", "INFO", trace, "Order %d created for user %d", order, user)
		items := 1 + rng.Intn(4)
		var bad bool
		total := 0
		for k := 0; k < items; k++ {
			sku := skus[rng.Intn(len(skus))]
			wh := warehouses[rng.Intn(len(warehouses))]
			qty := 1 + rng.Intn(3)
			price := 199 + rng.Intn(4000)
			total += qty * price
			t = t.Add(ms(1, 4))
			add(t, "orders", "INFO", trace, "processing line item sku=%s qty=%d", sku, qty)
			add(t, "inventory", "INFO", trace, "reserve request sku=%s warehouse=%s qty=%d", sku, wh, qty)
			if sku == "SKU-7731" && wh == "BLR-2" && t.After(deploy) {
				// The bug: a stale cached reservation with the old price.
				bad = true
				add(t, "inventory", "WARN", trace, "reservation cache hit for sku=%s warehouse=%s version=%d (db version=%d), serving cached price %d",
					sku, wh, 12, 13, price-50)
			} else {
				add(t, "inventory", "DEBUG", trace, "reservation cache miss for sku=%s warehouse=%s", sku, wh)
			}
			add(t, "inventory", "INFO", trace, "reserved sku=%s warehouse=%s qty=%d", sku, wh, qty)
		}
		t = t.Add(ms(5, 40))
		add(t, "payments", "INFO", trace, "Charging order %d amount=%d currency=INR", order, total)
		add(t, "payments", "INFO", trace, "charging order %d amount %d INR via gateway=razorpay", order, total)
		if bad {
			failed++
			add(t, "payments", "ERROR", trace, "charge rejected for order %d: amount mismatch expected=%d got=%d", order, total, total-50)
			t = t.Add(ms(1, 5))
			add(t, "orders", "ERROR", trace, "order %d failed: payment declined: AMOUNT_MISMATCH", order)
			add(t, "gateway", "WARN", trace, "POST /api/v2/orders 502 %dms", 30+rng.Intn(200))
			continue
		}
		if rng.Intn(400) == 0 {
			// Unrelated, rare failures that a careless reader might blame.
			add(t, "payments", "WARN", trace, "razorpay timeout after 3000ms for order %d, retrying", order)
		}
		add(t, "payments", "INFO", trace, "payment captured for order %d", order)
		t = t.Add(ms(1, 5))
		add(t, "orders", "INFO", trace, "order %d confirmed", order)
		add(t, "notifications", "INFO", trace, "queued email template=order_confirmed user=%d", user)
		add(t, "gateway", "INFO", trace, "POST /api/v2/orders 201 %dms", 20+rng.Intn(150))
	}
	// A loud red herring: a noisy but harmless error elsewhere.
	for s := 0; s < *minutes*60; s += 37 {
		add(start.Add(time.Duration(s)*time.Second), "notifications", "ERROR", "", "smtp relay rejected message: 421 too many connections, will retry")
	}

	sort.SliceStable(lines, func(i, j int) bool { return lines[i].t.Before(lines[j].t) })
	if err := write(*out, lines, rng); err != nil {
		log.Fatal(err)
	}
	ans := map[string]any{
		"root_cause":    "inventory 2.3.1 (deployed 10:40) serves stale cached reservations for SKU-7731 at warehouse BLR-2, so payments rejects the charge with an amount mismatch",
		"must_name":     []string{"inventory", "SKU-7731"},
		"should_name":   []string{"BLR-2", "cache", "2.3.1"},
		"red_herrings":  []string{"smtp relay", "razorpay timeout"},
		"failed_orders": failed,
		"lines":         len(lines),
	}
	b, _ := json.MarshalIndent(ans, "", "  ")
	os.WriteFile(filepath.Join(*out, "answer.json"), b, 0o644)
	os.WriteFile(filepath.Join(*out, "task.md"), []byte(task), 0o644)
	fmt.Printf("wrote %d lines (%d failed orders) to %s\n", len(lines), failed, *out)
}

const task = `Customers report that some orders have been failing since around 10:40 UTC
on 2026-12-07. The logs of all our services for 10:00-11:00 are in ./logs
(gzipped exports, one folder per service). Find the root cause: which service,
what exactly goes wrong, for which orders, and since when. Answer in a few
sentences, naming the evidence (log lines) you relied on.
`

// write lays the lines out like a log export: logs/<service>/<minute>.gz,
// one JSON object per line, the way Fluent Bit ships Kubernetes logs.
func write(out string, lines []line, rng *rand.Rand) error {
	files := map[string]*gzip.Writer{}
	var closers []func() error
	pods := map[string]string{}
	for _, svc := range []string{"gateway", "orders", "payments", "inventory", "notifications"} {
		pods[svc] = fmt.Sprintf("%s-%s-%s", svc, randName(rng, 9), randName(rng, 5))
	}
	for _, l := range lines {
		key := filepath.Join(out, "logs", l.service, l.t.Format("2006-01-02T15-04")+".gz")
		zw, ok := files[key]
		if !ok {
			if err := os.MkdirAll(filepath.Dir(key), 0o755); err != nil {
				return err
			}
			f, err := os.Create(key)
			if err != nil {
				return err
			}
			zw = gzip.NewWriter(f)
			files[key] = zw
			closers = append(closers, zw.Close, f.Close)
		}
		obj := map[string]any{
			"time": l.t.Format(time.RFC3339Nano), "level": l.level, "msg": l.msg,
			"kubernetes": map[string]any{"pod_name": pods[l.service], "namespace_name": "prod", "labels": map[string]string{"app": l.service}},
		}
		if l.trace != "" {
			obj["trace_id"] = l.trace
		}
		b, _ := json.Marshal(obj)
		zw.Write(append(b, '\n'))
	}
	for _, c := range closers {
		if err := c(); err != nil {
			return err
		}
	}
	return nil
}

func randName(rng *rand.Rand, n int) string {
	const alphabet = "bcdfghjklmnpqrstvwxz2456789"
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[rng.Intn(len(alphabet))]
	}
	return string(b)
}
