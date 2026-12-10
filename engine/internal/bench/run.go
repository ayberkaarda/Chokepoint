package bench

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"sync"
	"time"
)

// Run drives conc closed-loop workers against url for dur and returns the
// aggregate. Every request carries a context cancelled when dur elapses, so a
// hung upstream cannot keep Run alive past the deadline.
func Run(parent context.Context, client *http.Client, url string, conc int, dur time.Duration) Result {
	return RunBody(parent, client, url, conc, dur, nil)
}

// RunBody is Run with requests that POST body as application/json; a nil
// body sends GET requests without one.
func RunBody(parent context.Context, client *http.Client, url string, conc int, dur time.Duration, body []byte) Result {
	ctx, cancel := context.WithTimeout(parent, dur)
	defer cancel()

	lat := make([][]time.Duration, conc)
	errCounts := make([]int, conc)
	var wg sync.WaitGroup
	start := time.Now()
	for i := 0; i < conc; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for ctx.Err() == nil {
				t0 := time.Now()
				method, rd := http.MethodGet, io.Reader(http.NoBody)
				if body != nil {
					method, rd = http.MethodPost, bytes.NewReader(body)
				}
				req, err := http.NewRequestWithContext(ctx, method, url, rd)
				if err != nil {
					errCounts[i]++
					continue
				}
				if body != nil {
					req.Header.Set("Content-Type", "application/json")
				}
				resp, err := client.Do(req)
				if err != nil {
					// A request cut off by the end of the run is not an error.
					if ctx.Err() == nil {
						errCounts[i]++
					}
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if ctx.Err() != nil {
					continue
				}
				if resp.StatusCode >= 400 {
					errCounts[i]++
					continue
				}
				lat[i] = append(lat[i], time.Since(t0))
			}
		}(i)
	}
	wg.Wait()
	elapsed := time.Since(start)

	errs := 0
	for _, e := range errCounts {
		errs += e
	}
	return Aggregate(lat, errs, elapsed)
}
