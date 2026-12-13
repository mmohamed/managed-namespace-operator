// Command sink is a tiny HTTP server used by the live test suite to verify
// callback behavior (delivery counting, retries, timeouts, status codes).
//
// Endpoints (all under "/"):
//
//	/            -> 200, body "ok count=<n>" where n is the per-path request count
//	/fail        -> always 500
//	/flaky       -> fails the first ?fail=N requests with 500, then 200
//	/slow        -> sleeps ?delay=<duration> then 200
//	/code?code=N -> returns status N
//	/count       -> text/plain dump of per-path counts (path=count)
//	/reset       -> resets all counters
package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"sync"
	"time"
)

var (
	mu     sync.Mutex
	counts = map[string]int{}
)

func record(path string) int {
	mu.Lock()
	defer mu.Unlock()
	counts[path]++
	return counts[path]
}

func handler(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	n := record(path)
	q := r.URL.Query()

	write := func(format string, args ...any) {
		_, _ = fmt.Fprintf(w, format, args...)
	}

	switch path {
	case "/reset":
		mu.Lock()
		counts = map[string]int{}
		mu.Unlock()
		write("reset ok\n")
	case "/fail":
		http.Error(w, "injected failure", http.StatusInternalServerError)
	case "/flaky":
		maxFail, _ := strconv.Atoi(q.Get("fail"))
		if n <= maxFail {
			http.Error(w, "injected failure", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		write("ok count=%d\n", n)
	case "/slow":
		if d, err := time.ParseDuration(q.Get("delay")); err == nil {
			time.Sleep(d)
		}
		w.WriteHeader(http.StatusOK)
		write("ok count=%d\n", n)
	case "/code":
		code, _ := strconv.Atoi(q.Get("code"))
		if code > 0 {
			w.WriteHeader(code)
			write("status %d count %d\n", code, n)
			return
		}
		w.WriteHeader(http.StatusOK)
		write("ok count=%d\n", n)
	default:
		w.WriteHeader(http.StatusOK)
		write("ok count=%d\n", n)
	}
}

func countHandler(w http.ResponseWriter, _ *http.Request) {
	mu.Lock()
	paths := make([]string, 0, len(counts))
	for k := range counts {
		paths = append(paths, k)
	}
	mu.Unlock()
	sort.Strings(paths)
	w.Header().Set("Content-Type", "text/plain")
	for _, k := range paths {
		mu.Lock()
		_, _ = fmt.Fprintf(w, "%s=%d\n", k, counts[k])
		mu.Unlock()
	}
}

func main() {
	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/count", countHandler)
	mux.HandleFunc("/", handler)
	log.Printf("callback sink listening on %s", addr)
	log.Fatal(http.ListenAndServe(addr, mux))
}
