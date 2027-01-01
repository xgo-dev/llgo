package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"text/template"
	"time"
)

type lineItem struct {
	SKU        string `json:"sku"`
	Name       string `json:"name"`
	Qty        int    `json:"qty"`
	PriceCents int64  `json:"price_cents"`
}

type orderRequest struct {
	ID       int        `json:"id"`
	Customer string     `json:"customer"`
	Region   string     `json:"region"`
	Priority bool       `json:"priority"`
	Tags     []string   `json:"tags"`
	Items    []lineItem `json:"items"`
}

type receiptData struct {
	Order      orderRequest
	ItemCount  int
	TotalCents int64
}

type orderResponse struct {
	ID          int    `json:"id"`
	ItemCount   int    `json:"item_count"`
	TotalCents  int64  `json:"total_cents"`
	RenderedLen int    `json:"rendered_len"`
	Checksum    uint64 `json:"checksum"`
	Preview     string `json:"preview"`
}

type runSummary struct {
	Requests    int     `json:"requests"`
	Workers     int     `json:"workers"`
	ElapsedNS   int64   `json:"elapsed_ns"`
	ReqPerSec   float64 `json:"req_per_sec"`
	NSPerOp     float64 `json:"ns_per_op"`
	P50NS       int64   `json:"p50_ns"`
	P95NS       int64   `json:"p95_ns"`
	P99NS       int64   `json:"p99_ns"`
	Checksum    uint64  `json:"checksum"`
	RenderedAvg float64 `json:"rendered_avg"`
}

const receiptTmplText = `ORDER #{{.Order.ID}} | {{.Order.Customer}} [{{.Order.Region}}]{{if .Order.Priority}} PRIORITY{{end}}
TAGS: {{range $i, $t := .Order.Tags}}{{if $i}},{{end}}{{$t}}{{end}}
ITEMS ({{.ItemCount}}):
{{range .Order.Items}}- {{.SKU}} {{.Name}} x{{.Qty}} @{{.PriceCents}}
{{end}}TOTAL={{.TotalCents}}
`

var receiptTmpl = template.Must(template.New("receipt").Parse(receiptTmplText))

func fnv1a64(data []byte) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	var h uint64 = offset64
	for _, b := range data {
		h ^= uint64(b)
		h *= prime64
	}
	return h
}

func makeOrder(id int) orderRequest {
	regions := [4]string{"us-west", "us-east", "eu-central", "ap-east"}
	return orderRequest{
		ID:       id,
		Customer: fmt.Sprintf("acct-%05d", id%251),
		Region:   regions[id&3],
		Priority: id%5 == 0,
		Tags:     []string{"online", "verified", regions[(id+1)&3]},
		Items: []lineItem{
			{SKU: "SKU-A10", Name: "sensor-hub", Qty: 1 + (id % 3), PriceCents: 1495},
			{SKU: "SKU-B22", Name: "relay-board", Qty: 1 + ((id / 3) % 4), PriceCents: 2850},
			{SKU: "SKU-C39", Name: "power-module", Qty: 1 + ((id / 7) % 2), PriceCents: 4200},
		},
	}
}

func handleRender(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req orderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	_, _ = io.Copy(io.Discard, r.Body)

	var itemCount int
	var total int64
	for _, it := range req.Items {
		itemCount += it.Qty
		total += int64(it.Qty) * it.PriceCents
	}

	var rendered bytes.Buffer
	rendered.Grow(256)
	err := receiptTmpl.Execute(&rendered, receiptData{
		Order:      req,
		ItemCount:  itemCount,
		TotalCents: total,
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	raw := rendered.Bytes()
	previewLen := len(raw)
	if previewLen > 48 {
		previewLen = 48
	}
	resp := orderResponse{
		ID:          req.ID,
		ItemCount:   itemCount,
		TotalCents:  total,
		RenderedLen: len(raw),
		Checksum:    fnv1a64(raw),
		Preview:     string(raw[:previewLen]),
	}
	out, err := json.Marshal(resp)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}

func doRequest(client *http.Client, url string, id int) (orderResponse, int64, error) {
	reqPayload, err := json.Marshal(makeOrder(id))
	if err != nil {
		return orderResponse{}, 0, err
	}
	start := time.Now()
	httpResp, err := client.Post(url, "application/json", bytes.NewReader(reqPayload))
	if err != nil {
		return orderResponse{}, 0, err
	}
	body, readErr := io.ReadAll(httpResp.Body)
	httpResp.Body.Close()
	elapsed := time.Since(start).Nanoseconds()
	if readErr != nil {
		return orderResponse{}, elapsed, readErr
	}
	if httpResp.StatusCode != http.StatusOK {
		return orderResponse{}, elapsed, fmt.Errorf("status %d: %s", httpResp.StatusCode, string(body))
	}
	var resp orderResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return orderResponse{}, elapsed, err
	}
	if resp.ID != id {
		return orderResponse{}, elapsed, fmt.Errorf("response id=%d want %d", resp.ID, id)
	}
	return resp, elapsed, nil
}

func percentileSorted(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * p)
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func main() {
	requests := flag.Int("requests", 2000, "measured HTTP requests")
	warmup := flag.Int("warmup", 200, "warmup HTTP requests")
	workers := flag.Int("workers", 8, "concurrent worker goroutines")
	flag.Parse()

	if *requests <= 0 || *workers <= 0 || *warmup < 0 {
		fmt.Fprintln(os.Stderr, "invalid benchmark parameters")
		os.Exit(2)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/render", handleRender)
	srv := &http.Server{Handler: mux}
	go func() {
		_ = srv.Serve(ln)
	}()
	defer srv.Close()

	transport := &http.Transport{
		MaxIdleConns:        *workers * 2,
		MaxIdleConnsPerHost: *workers * 2,
		IdleConnTimeout:     30 * time.Second,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 30 * time.Second}
	url := "http://" + ln.Addr().String() + "/render"

	// Warmup pool and server connections.
	if *warmup > 0 {
		var wg sync.WaitGroup
		var nextWarm atomic.Int64
		var warmErr atomic.Value
		for range *workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					id := int(nextWarm.Add(1) - 1)
					if id >= *warmup {
						return
					}
					if _, _, err := doRequest(client, url, id); err != nil {
						warmErr.CompareAndSwap(nil, err)
						return
					}
				}
			}()
		}
		wg.Wait()
		if v := warmErr.Load(); v != nil {
			fmt.Fprintln(os.Stderr, "warmup failed:", v)
			os.Exit(1)
		}
	}

	latencies := make([]int64, *requests)
	var nextReq atomic.Int64
	var totalChecksum atomic.Uint64
	var totalRendered atomic.Int64
	var firstErr atomic.Value

	start := time.Now()
	var wg sync.WaitGroup
	for range *workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var localCheck uint64
			var localLen int64
			for {
				id := int(nextReq.Add(1) - 1)
				if id >= *requests {
					break
				}
				resp, latNS, err := doRequest(client, url, id)
				if err != nil {
					firstErr.CompareAndSwap(nil, err)
					return
				}
				latencies[id] = latNS
				localCheck += resp.Checksum
				localLen += int64(resp.RenderedLen)
			}
			totalChecksum.Add(localCheck)
			totalRendered.Add(localLen)
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)

	if v := firstErr.Load(); v != nil {
		fmt.Fprintln(os.Stderr, "benchmark failed:", v)
		os.Exit(1)
	}

	slices.Sort(latencies)
	elapsedNS := elapsed.Nanoseconds()
	if elapsedNS <= 0 {
		elapsedNS = 1
	}
	elapsedSec := float64(elapsedNS) / 1e9
	summary := runSummary{
		Requests:    *requests,
		Workers:     *workers,
		ElapsedNS:   elapsedNS,
		ReqPerSec:   float64(*requests) / elapsedSec,
		NSPerOp:     float64(elapsedNS) / float64(*requests),
		P50NS:       percentileSorted(latencies, 0.50),
		P95NS:       percentileSorted(latencies, 0.95),
		P99NS:       percentileSorted(latencies, 0.99),
		Checksum:    totalChecksum.Load(),
		RenderedAvg: float64(totalRendered.Load()) / float64(*requests),
	}
	raw, err := json.Marshal(summary)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(string(raw))
}
