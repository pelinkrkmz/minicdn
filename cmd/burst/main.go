// Command burst sends many simultaneous requests to one URL and summarises the
// answers. It shows what happens when a popular object expires.
//
// By default connections are opened gradually before the burst, because the
// operating system may refuse hundreds of new connections at once and that
// would hide the behaviour of the edge itself.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sync"
	"time"
)

func main() {
	rawURL := flag.String("url", "http://127.0.0.1:8080/", "URL to request")
	n := flag.Int("n", 1000, "number of simultaneous requests")
	warm := flag.Bool("warm", true, "open the connections before the burst")
	flag.Parse()

	target, err := url.Parse(*rawURL)
	if err != nil || target.Scheme != "http" || target.Port() == "" {
		fmt.Fprintln(os.Stderr, "-url must look like http://host:port/path")
		os.Exit(2)
	}

	var (
		mu        sync.Mutex
		wg        sync.WaitGroup
		outcomes  = map[string]int{}
		durations []time.Duration
		lastErr   error
		ready     sync.WaitGroup
		dialSlots = make(chan struct{}, 20)
		start     = make(chan struct{})
	)
	for range *n {
		wg.Add(1)
		ready.Add(1)
		go func() {
			defer wg.Done()
			client := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{}}
			if *warm {
				dialSlots <- struct{}{}
				if conn, err := dialWithRetry(target.Host); err == nil {
					client.Transport = &http.Transport{
						DialContext: func(context.Context, string, string) (net.Conn, error) { return conn, nil },
					}
				}
				<-dialSlots
			}
			ready.Done()
			<-start
			began := time.Now()
			outcome := "error"
			resp, err := client.Get(*rawURL)
			if err == nil {
				if _, err = io.Copy(io.Discard, resp.Body); err == nil {
					outcome = fmt.Sprintf("%d %s", resp.StatusCode, resp.Header.Get("X-Cache"))
				}
				resp.Body.Close()
			}
			took := time.Since(began)
			mu.Lock()
			defer mu.Unlock()
			outcomes[outcome]++
			if err != nil {
				lastErr = err
			}
			durations = append(durations, took)
		}()
	}
	ready.Wait()
	close(start)
	wg.Wait()

	fmt.Println("outcomes:", outcomes)
	if lastErr != nil {
		fmt.Println("last error:", lastErr)
	}
	if len(durations) > 0 {
		slices.Sort(durations)
		fmt.Println("median:", durations[len(durations)/2].Round(time.Millisecond),
			" slowest:", durations[len(durations)-1].Round(time.Millisecond))
	}
}

// dialWithRetry waits out refusals caused by a full accept queue.
func dialWithRetry(addr string) (conn net.Conn, err error) {
	for range 20 {
		if conn, err = net.Dial("tcp", addr); err == nil {
			return conn, nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return nil, err
}
