// Command soak runs a long, steady order flow against a running Nexus FIX
// Bridge (through its oneZero sessions, as the Hub would) and samples the
// bridge's /metrics, to show that memory, goroutines and latency stay flat.
//
// Use it against okx-fake or OKX demo, never a live account:
//
//	HUBSIM_QUOTE_PASSWORD=... HUBSIM_TRADE_PASSWORD=... \
//	  soak -duration 72h -rate 50 -metrics http://127.0.0.1:8080/metrics -out soak.csv
//
// Every sample is a CSV row; the run ends with a JSON verdict and exits 1 if
// memory or goroutines grew beyond the limits after warm-up, any order went
// unanswered, or a sample could not be taken for too long.
package main

import (
	"bufio"
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/hubsim"
)

type sample struct {
	At         time.Time
	RSSMB      float64
	HeapMB     float64
	Goroutines float64
	Sent       int
	Done       int
	Rejected   int
	P99ms      float64 // client round trip, this interval
}

func main() {
	host := flag.String("host", "127.0.0.1", "bridge host")
	qPort := flag.Int("quote-port", 10528, "quote session port")
	tPort := flag.Int("trade-port", 10529, "trade session port")
	hubQ := flag.String("hub-quote-compid", "API-MentoMarkets_OKX_Q", "Hub CompID on the quote session")
	hubT := flag.String("hub-trade-compid", "API-MentoMarkets_OKX_T", "Hub CompID on the trade session")
	brQ := flag.String("bridge-quote-compid", "OKXBridge_Q", "bridge CompID on the quote session")
	brT := flag.String("bridge-trade-compid", "OKXBridge_T", "bridge CompID on the trade session")
	dict := flag.String("dict", "spec/ONEZERO44.xml", "FIX data dictionary")
	symbol := flag.String("symbol", "BTCUSD", "symbol to trade")
	qty := flag.String("qty", "0.001", "order quantity")
	buyPx := flag.String("buy-px", "", "limit price for buys (default: best ask from market data)")
	sellPx := flag.String("sell-px", "", "limit price for sells (default: best bid)")
	rate := flag.Float64("rate", 20, "orders per second")
	duration := flag.Duration("duration", 10*time.Minute, "how long to run")
	every := flag.Duration("sample", 10*time.Second, "sampling interval")
	metrics := flag.String("metrics", "http://127.0.0.1:8080/metrics", "the bridge's /metrics URL")
	out := flag.String("out", "soak.csv", "CSV output")
	warmup := flag.Float64("warmup", 0.25, "fraction of the run ignored before judging growth")
	maxGrowth := flag.Float64("max-growth", 0.20, "allowed growth of heap and RSS after warm-up (0.20 = 20%) on top of -slack-mb")
	slackMB := flag.Float64("slack-mb", 16, "allowed absolute growth in MB")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	hub, err := hubsim.Start(log, 30, *dict, []hubsim.Session{
		{Name: "quote", SenderCompID: *hubQ, TargetCompID: *brQ, Host: *host, Port: *qPort, Password: os.Getenv("HUBSIM_QUOTE_PASSWORD")},
		{Name: "trade", SenderCompID: *hubT, TargetCompID: *brT, Host: *host, Port: *tPort, Password: os.Getenv("HUBSIM_TRADE_PASSWORD")},
	})
	if err != nil {
		fail("start: %v", err)
	}
	defer hub.Stop()
	if err := hub.WaitLogon(30*time.Second, "quote", "trade"); err != nil {
		fail("logon: %v", err)
	}
	if err := hub.SubscribeMD("quote", "soak", "1", 1, *symbol); err != nil {
		fail("subscribe: %v", err)
	}

	var mu sync.Mutex
	bid, ask := "", ""
	go func() {
		for q := range hub.Quotes {
			if q.Symbol == *symbol && len(q.Bids) > 0 && len(q.Asks) > 0 {
				mu.Lock()
				bid, ask = q.Bids[0].Px, q.Asks[0].Px
				mu.Unlock()
			}
		}
	}()
	for start := time.Now(); ; {
		mu.Lock()
		ok := bid != ""
		mu.Unlock()
		if ok {
			break
		}
		if time.Since(start) > 30*time.Second {
			fail("no market data for %s", *symbol)
		}
		time.Sleep(100 * time.Millisecond)
	}

	pending := map[string]time.Time{}
	var rtts []time.Duration
	sent, done, rejected := 0, 0, 0
	go func() {
		for x := range hub.Execs {
			if x.OrdStatus != "2" && x.OrdStatus != "4" && x.OrdStatus != "8" {
				continue
			}
			mu.Lock()
			if t0, ok := pending[x.ClOrdID]; ok {
				delete(pending, x.ClOrdID)
				done++
				rtts = append(rtts, time.Since(t0))
				if x.OrdStatus == "8" {
					rejected++
					log.Warn("reject", "clOrdId", x.ClOrdID, "text", x.Text)
				}
			}
			mu.Unlock()
		}
	}()

	f, err := os.Create(*out)
	if err != nil {
		fail("%v", err)
	}
	defer f.Close()
	w := csv.NewWriter(f)
	_ = w.Write([]string{"time", "rss_mb", "heap_mb", "goroutines", "sent", "done", "rejected", "p99_ms"})

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	tick := time.NewTicker(time.Duration(float64(time.Second) / *rate))
	defer tick.Stop()
	samp := time.NewTicker(*every)
	defer samp.Stop()
	end := time.After(*duration)
	var samples []sample
	lastOK := time.Now()
	day := time.Now().UTC().Format("0102")
	for running := true; running; {
		select {
		case <-tick.C:
			mu.Lock()
			side, px := "1", ask
			if sent%2 == 1 {
				side, px = "2", bid
			}
			if side == "1" && *buyPx != "" {
				px = *buyPx
			}
			if side == "2" && *sellPx != "" {
				px = *sellPx
			}
			id := "S" + day + strconv.Itoa(sent)
			pending[id] = time.Now()
			sent++
			mu.Unlock()
			if err := hub.SendOrder("trade", hubsim.Order{ClOrdID: id, Symbol: *symbol, Side: side, OrdType: "2", TIF: "3",
				Qty: *qty, Price: px, OnBehalfOf: "SOAK", Account: "soak"}); err != nil {
				log.Warn("send", "err", err)
			}
		case <-samp.C:
			m, err := scrape(*metrics)
			if err != nil {
				log.Warn("metrics", "err", err)
				if time.Since(lastOK) > 5*time.Minute {
					fail("no metrics for 5 minutes: %v", err)
				}
				continue
			}
			lastOK = time.Now()
			mu.Lock()
			s := sample{At: time.Now().UTC(), RSSMB: m["process_resident_memory_bytes"] / (1 << 20),
				HeapMB: m["go_memstats_heap_inuse_bytes"] / (1 << 20), Goroutines: m["go_goroutines"],
				Sent: sent, Done: done, Rejected: rejected, P99ms: p99(rtts)}
			rtts = rtts[:0]
			mu.Unlock()
			samples = append(samples, s)
			_ = w.Write([]string{s.At.Format(time.RFC3339), f1(s.RSSMB), f1(s.HeapMB), f1(s.Goroutines),
				strconv.Itoa(s.Sent), strconv.Itoa(s.Done), strconv.Itoa(s.Rejected), f1(s.P99ms)})
			w.Flush()
			log.Info("sample", "rss_mb", f1(s.RSSMB), "heap_mb", f1(s.HeapMB), "goroutines", s.Goroutines, "done", s.Done, "rejected", s.Rejected, "p99_ms", f1(s.P99ms))
		case <-end:
			running = false
		case <-stop:
			running = false
		}
	}
	time.Sleep(3 * time.Second) // last answers
	mu.Lock()
	unanswered := len(pending)
	mu.Unlock()
	v := judge(samples, *warmup, *maxGrowth, *slackMB)
	v.Sent, v.Unanswered, v.Rejected = sent, unanswered, rejected
	if unanswered > 0 {
		v.Pass = false
		v.Reasons = append(v.Reasons, fmt.Sprintf("%d orders never got a final report", unanswered))
	}
	b, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(b))
	if !v.Pass {
		os.Exit(1)
	}
}

// Verdict is the soak result.
type Verdict struct {
	Pass                bool     `json:"pass"`
	Reasons             []string `json:"reasons,omitempty"`
	Samples             int      `json:"samples"`
	Sent                int      `json:"sent"`
	Rejected            int      `json:"rejected"`
	Unanswered          int      `json:"unanswered"`
	HeapStartMB         float64  `json:"heap_after_warmup_mb"`
	HeapEndMB           float64  `json:"heap_end_mb"`
	RSSStartMB          float64  `json:"rss_after_warmup_mb"`
	RSSEndMB            float64  `json:"rss_end_mb"`
	GoroutinesStart     float64  `json:"goroutines_after_warmup"`
	GoroutinesEnd       float64  `json:"goroutines_end"`
	WorstIntervalP99ms  float64  `json:"worst_interval_p99_ms"`
	MedianIntervalP99ms float64  `json:"median_interval_p99_ms"`
}

// judge compares the median of the first and the last quarter of the
// samples after warm-up (medians ignore GC sawtooth).
func judge(s []sample, warmup, growth, slack float64) Verdict {
	v := Verdict{Pass: true, Samples: len(s)}
	if len(s) < 8 {
		v.Pass = false
		v.Reasons = append(v.Reasons, "too few samples to judge (run longer or sample more often)")
		return v
	}
	s = s[int(float64(len(s))*warmup):]
	q := len(s) / 4
	if q < 1 {
		q = 1
	}
	first, last := s[:q], s[len(s)-q:]
	med := func(xs []sample, f func(sample) float64) float64 {
		vs := make([]float64, len(xs))
		for i, x := range xs {
			vs[i] = f(x)
		}
		sort.Float64s(vs)
		return vs[len(vs)/2]
	}
	heap := func(x sample) float64 { return x.HeapMB }
	rss := func(x sample) float64 { return x.RSSMB }
	gor := func(x sample) float64 { return x.Goroutines }
	v.HeapStartMB, v.HeapEndMB = med(first, heap), med(last, heap)
	v.RSSStartMB, v.RSSEndMB = med(first, rss), med(last, rss)
	v.GoroutinesStart, v.GoroutinesEnd = med(first, gor), med(last, gor)
	if v.HeapEndMB > v.HeapStartMB*(1+growth)+slack {
		v.Pass = false
		v.Reasons = append(v.Reasons, fmt.Sprintf("heap grew from %.1f to %.1f MB", v.HeapStartMB, v.HeapEndMB))
	}
	if v.RSSEndMB > v.RSSStartMB*(1+growth)+slack {
		v.Pass = false
		v.Reasons = append(v.Reasons, fmt.Sprintf("RSS grew from %.1f to %.1f MB", v.RSSStartMB, v.RSSEndMB))
	}
	if v.GoroutinesEnd > v.GoroutinesStart*1.1+10 {
		v.Pass = false
		v.Reasons = append(v.Reasons, fmt.Sprintf("goroutines grew from %.0f to %.0f", v.GoroutinesStart, v.GoroutinesEnd))
	}
	var ps []float64
	for _, x := range s {
		ps = append(ps, x.P99ms)
		v.WorstIntervalP99ms = math.Max(v.WorstIntervalP99ms, x.P99ms)
	}
	sort.Float64s(ps)
	v.MedianIntervalP99ms = ps[len(ps)/2]
	return v
}

// scrape reads the untyped and gauge values of a Prometheus text page.
func scrape(url string) (map[string]float64, error) {
	c := &http.Client{Timeout: 5 * time.Second}
	resp, err := c.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	out := map[string]float64{}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || line[0] == '#' || strings.Contains(line, "{") {
			continue
		}
		name, val, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		if x, err := strconv.ParseFloat(strings.Fields(val)[0], 64); err == nil {
			out[name] = x
		}
	}
	return out, sc.Err()
}

func p99(ds []time.Duration) float64 {
	if len(ds) == 0 {
		return 0
	}
	s := append([]time.Duration(nil), ds...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return float64(s[int(float64(len(s)-1)*0.99)].Microseconds()) / 1000
}

func f1(x float64) string { return strconv.FormatFloat(x, 'f', 1, 64) }

func fail(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "soak: "+format+"\n", a...)
	os.Exit(2)
}
