package main

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestRequire204ChecksTLSAndDoesNotBypassDialer(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/good", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	mux.HandleFunc("/blocked", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "not logged", 403) })
	mux.HandleFunc("/redirect", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/good", 302) })
	mux.HandleFunc("/stalled", func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	service := httptest.NewTLSServer(mux)
	defer service.Close()
	transport := service.Client().Transport.(*http.Transport)
	ctx := context.Background()
	if got := check204(ctx, service.URL+"/blocked", transport); got != "http_403" {
		t.Fatalf("unexpected classification: %s", got)
	}
	if !require204(ctx, service.URL+"/good", transport) || require204(ctx, service.URL+"/redirect", transport) {
		t.Fatal("HTTPS 204 or redirect was classified incorrectly")
	}
	untrusted := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}}
	if require204(ctx, service.URL+"/good", untrusted) {
		t.Fatal("untrusted TLS certificate passed")
	}
	closedTunnel := transport.Clone()
	closedTunnel.DialContext = func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("tunnel disconnected")
	}
	if require204(ctx, service.URL+"/good", closedTunnel) {
		t.Fatal("HTTPS bypassed the disconnected tunnel")
	}
	deadline, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if require204(deadline, service.URL+"/stalled", transport) {
		t.Fatal("timed-out HTTPS request passed")
	}
}
