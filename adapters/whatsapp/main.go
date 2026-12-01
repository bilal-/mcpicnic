package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func failure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errMissing):
		writeJSON(w, 404, map[string]string{"error": "not_found"})
	case errors.Is(err, errBusy):
		writeJSON(w, 409, map[string]string{"error": "pairing_in_progress"})
	case errors.Is(err, errRemoteUnlink):
		writeJSON(w, 502, map[string]string{"error": "remote_unlink_unconfirmed"})
	default:
		writeJSON(w, 503, map[string]string{"error": "unavailable"})
	}
}
func handler(m *manager, token string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	mux.HandleFunc("POST /v1/pairings", func(w http.ResponseWriter, r *http.Request) {
		content, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		var req struct {
			Label   string             `json:"label"`
			History ownerHistoryPolicy `json:"history"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048))
		dec.DisallowUnknownFields()
		if content != "application/json" || dec.Decode(&req) != nil || dec.Decode(&struct{}{}) != io.EOF {
			writeJSON(w, 400, map[string]string{"error": "invalid_request"})
			return
		}
		req.Label = strings.TrimSpace(req.Label)
		if req.Label == "" || utf8.RuneCountInString(req.Label) > 64 || strings.IndexFunc(req.Label, unicode.IsControl) >= 0 {
			writeJSON(w, 400, map[string]string{"error": "invalid_label"})
			return
		}
		if !req.History.valid() {
			writeJSON(w, 400, map[string]string{"error": "invalid_history"})
			return
		}
		p, err := m.beginWithHistory(r.Context(), r.Header.Get("X-MCPicnic-Owner"), req.Label, req.History)
		if err != nil {
			failure(w, err)
			return
		}
		writeJSON(w, 201, p)
	})
	mux.HandleFunc("GET /v1/pairings/current", func(w http.ResponseWriter, r *http.Request) {
		p, err := m.current(r.Context(), r.Header.Get("X-MCPicnic-Owner"))
		if err != nil {
			failure(w, err)
			return
		}
		if p == nil {
			w.WriteHeader(204)
			return
		}
		writeJSON(w, 200, p)
	})
	for _, verb := range []string{"GET", "DELETE"} {
		mux.HandleFunc(verb+" /v1/pairings/{id}", func(w http.ResponseWriter, r *http.Request) {
			p, err := m.status(r.Header.Get("X-MCPicnic-Owner"), r.PathValue("id"), r.Method == "DELETE")
			if err != nil {
				failure(w, err)
				return
			}
			writeJSON(w, 200, p)
		})
	}
	mux.HandleFunc("POST /v1/connections/{id}/operations/{op}", m.handleOperation)
	mux.HandleFunc("GET /v1/connections", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string][]connection{"connections": m.list(r.Header.Get("X-MCPicnic-Owner"))})
	})
	mux.HandleFunc("DELETE /v1/connections/{id}/history", func(w http.ResponseWriter, r *http.Request) {
		if err := m.disableHistory(r.Context(), r.Header.Get("X-MCPicnic-Owner"), r.PathValue("id")); err != nil {
			failure(w, err)
			return
		}
		w.WriteHeader(204)
	})
	mux.HandleFunc("DELETE /v1/connections/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := m.unlink(r.Header.Get("X-MCPicnic-Owner"), r.PathValue("id")); err != nil {
			failure(w, err)
			return
		}
		w.WriteHeader(204)
	})
	expected := sha256.Sum256([]byte("Bearer " + token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		received := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if subtle.ConstantTimeCompare(received[:], expected[:]) != 1 {
			w.WriteHeader(401)
			return
		}
		owner := r.Header.Get("X-MCPicnic-Owner")
		if r.URL.Path != "/healthz" && (owner == "" || len(owner) > 256 || len(r.Header.Values("X-MCPicnic-Owner")) != 1) {
			w.WriteHeader(400)
			return
		}
		mux.ServeHTTP(w, r)
	})
}
func run() error {
	addr := os.Getenv("MCPICNIC_LISTEN_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8788"
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return errors.New("listen address must be loopback")
	}
	token, root := os.Getenv("MCPICNIC_ADAPTER_TOKEN"), os.Getenv("MCPICNIC_STATE_DIR")
	if len(token) < 32 || !filepath.IsAbs(root) {
		return errors.New("set the adapter token and an absolute state directory")
	}
	syscall.Umask(0077)
	m, err := newManager(root, openDevice)
	if err != nil {
		return errors.New("could not open private state directory")
	}
	// The process may have to exit if the provider transport fails to stop.
	defer func() {
		drained := make(chan struct{})
		go func() { m.close(); close(drained) }()
		select {
		case <-drained:
		case <-time.After(12 * time.Second):
		}
	}()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return errors.New("could not bind adapter listener")
	}
	srv := &http.Server{Handler: handler(m, token), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 8 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 8192}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	stopped := make(chan error, 1)
	go func() { stopped <- srv.Serve(ln) }()
	select {
	case err = <-stopped:
		return err
	case <-ctx.Done():
	}
	grace, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := srv.Shutdown(grace); err != nil {
		return srv.Close()
	}
	return nil
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
