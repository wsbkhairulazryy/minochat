// Command loadtest simulates many website visitors chatting at once and
// reports response times. Point it at a test copy of MinoChat, never at the
// live one: it creates real conversations.
//
//	go run ./cmd/loadtest -base https://staging.example.com -company mino-ai -visitors 300
//
// Each visitor keeps a live-update stream open, sends messages with a pause
// between them and reloads their thread, as the widget does. Visitors come
// from different made-up addresses (X-Forwarded-For), so the server must run
// with TRUST_PROXY_HEADERS=true for the per-address limits to treat them as
// different people.
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"flag"
	"fmt"
	"io"
	"math"
	mrand "math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type sample struct {
	op  string
	d   time.Duration
	err bool
}

func main() {
	base := flag.String("base", "http://localhost:8080", "MinoChat address")
	company := flag.String("company", "mino-ai", "company slug (from the widget code)")
	visitors := flag.Int("visitors", 100, "visitors chatting at the same time")
	messages := flag.Int("messages", 5, "messages each visitor sends")
	pause := flag.Duration("pause", 3*time.Second, "average pause between a visitor's messages")
	ramp := flag.Duration("ramp", 10*time.Second, "time over which visitors arrive")
	flag.Parse()

	client := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 1000}}
	results := make(chan sample, 10000)
	var streams, streamEvents atomic.Int64
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup
	start := time.Now()
	for i := 0; i < *visitors; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			time.Sleep(time.Duration(float64(*ramp) * float64(i) / float64(*visitors)))
			v := visitor{base: *base, company: *company, client: client, token: token(), ip: fmt.Sprintf("10.%d.%d.%d", i/65536%256, i/256%256, i%256+1)}
			v.run(ctx, *messages, *pause, results, &streams, &streamEvents)
		}(i)
	}
	var all []sample
	done := make(chan struct{})
	go func() {
		for s := range results {
			all = append(all, s)
		}
		close(done)
	}()
	wg.Wait()
	elapsed := time.Since(start)
	cancel()
	close(results)
	<-done
	report(all, elapsed, *visitors, streams.Load(), streamEvents.Load())
}

type visitor struct {
	base, company, token, ip string
	client                   *http.Client
}

func token() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (v visitor) do(method, path string, form url.Values) (int, error) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, _ := http.NewRequest(method, v.base+path, body)
	req.Header.Set("X-Visitor-Token", v.token)
	req.Header.Set("X-Forwarded-For", v.ip)
	req.Header.Set("HX-Request", "true")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	res, err := v.client.Do(req)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, res.Body)
	res.Body.Close()
	return res.StatusCode, nil
}

func (v visitor) timed(op string, out chan<- sample, f func() (int, error)) {
	t := time.Now()
	code, err := f()
	out <- sample{op: op, d: time.Since(t), err: err != nil || code >= 400}
}

func (v visitor) run(ctx context.Context, n int, pause time.Duration, out chan<- sample, streams, events *atomic.Int64) {
	p := "/widget/" + v.company
	v.timed("open chat", out, func() (int, error) { return v.do(http.MethodGet, p+"/chat", nil) })
	for m := 0; m < n; m++ {
		form := url.Values{"body": {fmt.Sprintf("Load test message %d: how long does delivery take?", m+1)}}
		v.timed("send message", out, func() (int, error) { return v.do(http.MethodPost, p+"/messages", form) })
		if m == 0 {
			go v.stream(ctx, streams, events)
		}
		v.timed("load thread", out, func() (int, error) { return v.do(http.MethodGet, p+"/thread", nil) })
		time.Sleep(time.Duration(float64(pause) * (0.5 + mrand.Float64())))
	}
}

// stream holds the visitor's live-update connection open, as the widget does.
func (v visitor) stream(ctx context.Context, streams, events *atomic.Int64) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, v.base+"/widget/"+v.company+"/live?token="+v.token, nil)
	req.Header.Set("X-Forwarded-For", v.ip)
	res, err := (&http.Client{}).Do(req)
	if err != nil {
		return
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return
	}
	streams.Add(1)
	sc := bufio.NewScanner(res.Body)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "event:") {
			events.Add(1)
		}
	}
}

func report(all []sample, elapsed time.Duration, visitors int, streams, events int64) {
	byOp := map[string][]time.Duration{}
	errs := map[string]int{}
	for _, s := range all {
		byOp[s.op] = append(byOp[s.op], s.d)
		if s.err {
			errs[s.op]++
		}
	}
	fmt.Printf("%d visitors, %d requests in %s (%.1f requests/s)\n", visitors, len(all), elapsed.Round(time.Second), float64(len(all))/elapsed.Seconds())
	fmt.Printf("live streams opened: %d, live events received: %d\n\n", streams, events)
	fmt.Printf("%-14s %7s %7s %9s %9s %9s %9s\n", "", "count", "errors", "p50", "p95", "p99", "max")
	ops := make([]string, 0, len(byOp))
	for op := range byOp {
		ops = append(ops, op)
	}
	sort.Strings(ops)
	failed := false
	for _, op := range ops {
		d := byOp[op]
		sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
		q := func(p float64) time.Duration {
			return d[int(math.Min(float64(len(d)-1), math.Ceil(p*float64(len(d)))-1))]
		}
		fmt.Printf("%-14s %7d %7d %9s %9s %9s %9s\n", op, len(d), errs[op], q(0.5).Round(time.Millisecond), q(0.95).Round(time.Millisecond), q(0.99).Round(time.Millisecond), d[len(d)-1].Round(time.Millisecond))
		failed = failed || errs[op] > 0
	}
	if failed {
		os.Exit(1)
	}
}
