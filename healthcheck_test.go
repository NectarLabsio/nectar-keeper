package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProbeHealth(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ok.Close()
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer bad.Close()

	if got := probeHealth(ok.URL); got != 0 {
		t.Fatalf("healthy endpoint: exit %d, want 0", got)
	}
	if got := probeHealth(bad.URL); got != 1 {
		t.Fatalf("503 endpoint: exit %d, want 1", got)
	}
	if got := probeHealth("http://127.0.0.1:1/healthz"); got != 1 {
		t.Fatalf("closed port: exit %d, want 1", got)
	}
}
