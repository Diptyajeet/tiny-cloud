// Command app is deployed by the end-to-end tests.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	version, _ := os.ReadFile("version")
	started := time.Now()
	h := func(p string, f func(w http.ResponseWriter, r *http.Request)) { http.HandleFunc(p, f) }
	h("/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(5 * time.Millisecond)
		fmt.Fprintf(w, "%s", version)
	})
	h("/health", func(w http.ResponseWriter, _ *http.Request) {
		if os.Getenv("HEALTH") == "bad" || string(version) == "sick" {
			http.Error(w, "sick", http.StatusServiceUnavailable)
		}
		_ = started
	})
	h("/slow", func(w http.ResponseWriter, _ *http.Request) { time.Sleep(3 * time.Second); fmt.Fprint(w, "done") })
	h("/host", func(w http.ResponseWriter, _ *http.Request) { n, _ := os.Hostname(); fmt.Fprint(w, n) })
	h("/env", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, os.Getenv(r.URL.Query().Get("name"))) })
	h("/say", func(w http.ResponseWriter, r *http.Request) { fmt.Println(r.URL.Query().Get("text")) })
	h("/exit", func(http.ResponseWriter, *http.Request) { fmt.Println("exit requested"); os.Exit(3) })
	h("/data", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			b, _ := io.ReadAll(r.Body)
			if err := os.WriteFile("/data/file", b, 0o600); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
			return
		}
		b, err := os.ReadFile("/data/file")
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		_, _ = w.Write(b)
	})
	if string(version) == "crash" {
		fmt.Println("cannot start: this release is broken")
		os.Exit(1)
	}
	s := &http.Server{Addr: ":" + os.Getenv("PORT")}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		_ = s.Shutdown(c)
	}()
	if err := s.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		fmt.Println(err)
		os.Exit(1)
	}
	<-done
}
