// Command probe is a small HTTP server with healthy, degraded, failing and
// slow endpoints for trying out health checks locally.
package main

import (
	"fmt"
	"log"
	"net/http"
	"time"
)

func main() {
	http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "ok")
	})
	http.HandleFunc("/bad", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "degraded")
	})
	http.HandleFunc("/gateway", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad gateway", http.StatusBadGateway)
	})
	http.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(5 * time.Second):
			fmt.Fprintln(w, "ok")
		case <-r.Context().Done():
		}
	})

	const addr = "127.0.0.1:8080"
	log.Printf("listening on http://%s", addr)
	log.Fatal(http.ListenAndServe(addr, nil))
}
