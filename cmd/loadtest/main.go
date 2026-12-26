// Command loadtest sends many requests at once and shows how long they take.
// The API key comes from BAWABA_KEY. To measure what the gateway adds, run it
// against the fake model too and compare.
//
// Usage: go run ./cmd/loadtest -c 100 -n 5000
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"
)

type sample struct {
	status    int // 0 = no answer
	firstByte time.Duration
	total     time.Duration
	err       error
}

func main() {
	url := flag.String("url", "http://localhost:8080/v1/chat/completions", "address to test")
	model := flag.String("model", "fake", "model or route")
	clients := flag.Int("c", 50, "requests at the same time")
	requests := flag.Int("n", 1000, "total requests")
	stream := flag.Bool("stream", false, "ask for streaming")
	ramp := flag.Duration("ramp", 2*time.Millisecond, "wait between the first requests, so clients do not all connect at once")
	flag.Parse()

	if err := run(*url, *model, *clients, *requests, *stream, *ramp); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(url, model string, clients, requests int, stream bool, ramp time.Duration) error {
	if clients < 1 || requests < 1 {
		return errors.New("-c and -n must be above 0")
	}
	body, err := json.Marshal(map[string]any{
		"model": model, "stream": stream, "max_tokens": 100,
		"messages": []any{map[string]string{"role": "user", "content": "Say hello"}},
	})
	if err != nil {
		return err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns, transport.MaxIdleConnsPerHost = 0, clients // keep every connection
	client := &http.Client{Transport: transport, Timeout: time.Minute}

	// Each worker is one client that sends its next request after the answer.
	jobs := make(chan struct{})
	samples := make(chan sample, requests)
	start := time.Now()
	var wg sync.WaitGroup
	for range clients {
		wg.Go(func() {
			for range jobs {
				samples <- send(client, url, body)
			}
		})
	}
	for i := range requests {
		jobs <- struct{}{}
		if i < clients {
			time.Sleep(ramp)
		}
	}
	close(jobs)
	wg.Wait()
	elapsed := time.Since(start)
	close(samples)

	statuses := map[int]int{}
	var failure error
	var first, total []time.Duration
	for s := range samples {
		statuses[s.status]++
		if s.err != nil {
			failure = s.err
		}
		if s.status == http.StatusOK {
			first = append(first, s.firstByte)
			total = append(total, s.total)
		}
	}
	fmt.Printf("%d requests, %d at once, %.1f s, %.0f per second, statuses %v\n",
		requests, clients, elapsed.Seconds(), float64(requests)/elapsed.Seconds(), statuses)
	if failure != nil {
		fmt.Println("status 0 = no complete answer, for example:", failure)
	}
	show("first byte", first)
	show("total", total)
	return nil
}

func send(client *http.Client, url string, body []byte) sample {
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return sample{err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	if key := os.Getenv("BAWABA_KEY"); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}

	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return sample{err: err}
	}
	defer resp.Body.Close()

	one := make([]byte, 1)
	if _, err := io.ReadFull(resp.Body, one); err != nil {
		return sample{err: err}
	}
	s := sample{status: resp.StatusCode, firstByte: time.Since(start)}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return sample{err: err} // the answer was cut
	}
	s.total = time.Since(start)
	return s
}

// show prints percentiles: p99 means that 99% of the requests were faster.
func show(name string, times []time.Duration) {
	if len(times) == 0 {
		return
	}
	slices.Sort(times)
	at := func(p float64) string {
		d := times[int(p*float64(len(times)-1))]
		return fmt.Sprintf("%.1f ms", float64(d.Microseconds())/1000)
	}
	fmt.Printf("%-10s  p50 %-10s p95 %-10s p99 %-10s max %s\n", name, at(0.50), at(0.95), at(0.99), at(1))
}
