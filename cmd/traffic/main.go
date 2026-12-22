// Command traffic sends a steady stream of requests in which a few pages are
// much more popular than the rest, as on a real site. It fills the dashboard.
package main

import (
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"time"
)

func main() {
	base := flag.String("url", "http://127.0.0.1:8000", "base URL")
	rps := flag.Int("rps", 50, "requests per second (1-1000)")
	pages := flag.Uint64("pages", 200, "number of different pages")
	flag.Parse()
	if *rps < 1 || *rps > 1000 || *pages < 1 {
		fmt.Println("traffic: -rps must be 1-1000 and -pages at least 1")
		return
	}

	const maxInFlight = 200 // stop piling up requests if the site is stuck
	client := &http.Client{
		Timeout:   10 * time.Second,
		Transport: &http.Transport{MaxIdleConnsPerHost: maxInFlight},
	}
	popularity := rand.NewZipf(rand.New(rand.NewPCG(1, 2)), 1.2, 1, *pages-1)
	slots := make(chan struct{}, maxInFlight)

	fmt.Printf("sending %d requests per second to %s\n", *rps, *base)
	for range time.Tick(time.Second / time.Duration(*rps)) {
		url := fmt.Sprintf("%s/page/%d", *base, popularity.Uint64())
		select {
		case slots <- struct{}{}:
		default:
			continue
		}
		go func() {
			defer func() { <-slots }()
			if resp, err := client.Get(url); err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}()
	}
}
