package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"time"
)

func server(h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second,
		IdleTimeout: 75 * time.Second, MaxHeaderBytes: 8192,
		// Avoid printing request or connection details to stderr.
		ErrorLog: log.New(io.Discard, "", 0),
	}
}

func serve(ctx context.Context, address, healthAddress string, h http.Handler) error {
	var lc net.ListenConfig
	api, err := lc.Listen(ctx, "tcp", address)
	if err != nil {
		return errors.New("cannot listen on UMMKA_LISTEN")
	}
	probes, err := lc.Listen(ctx, "tcp", healthAddress)
	if err != nil {
		_ = api.Close()
		return errors.New("cannot listen on UMMKA_HEALTH_LISTEN")
	}
	return serveListeners(ctx, api, probes, h)
}

func serveListeners(ctx context.Context, api, probes net.Listener, h http.Handler) error {
	health := http.NewServeMux()
	health.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	web, system := server(h), server(health)
	stopped := make(chan error, 2)
	go func() { stopped <- web.Serve(api) }()
	go func() { stopped <- system.Serve(probes) }()
	var failure error
	select {
	case <-ctx.Done():
	case <-stopped:
		failure = errors.New("HTTP listener stopped unexpectedly")
	}
	drain, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	probesDone := make(chan error, 1)
	go func() { probesDone <- system.Shutdown(drain) }()
	if err := errors.Join(web.Shutdown(drain), <-probesDone); err != nil {
		_ = web.Close()
		_ = system.Close()
		return errors.New("HTTP shutdown failed")
	}
	return failure
}
