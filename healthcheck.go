package main

import (
	"fmt"
	"net/http"
	"os"
	"time"
)

// runHealthcheck probes the keeper's own /healthz on localhost and returns a
// process exit code (0 healthy, 1 not). It backs the image's HEALTHCHECK so
// the distroless runtime needs no shell or HTTP client binary.
func runHealthcheck(port string) int {
	return probeHealth("http://127.0.0.1:" + port + "/healthz")
}

func probeHealth(url string) int {
	c := &http.Client{Timeout: 4 * time.Second}
	resp, err := c.Get(url)
	if err != nil {
		fmt.Fprintf(os.Stderr, "healthcheck: %v\n", err)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "healthcheck: %s returned %d\n", url, resp.StatusCode)
		return 1
	}
	return 0
}
