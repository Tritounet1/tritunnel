package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"tritunnel/internal/server"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	addr := flag.String("addr", env("TRITUNNEL_ADDR", "localhost:8080"), "HTTP listen address (TRITUNNEL_ADDR)")
	publicURL := flag.String("public-url", env("TRITUNNEL_PUBLIC_URL", "http://tunnel.localhost:8080"), "public base URL; tunnels get <name>.<its host> (TRITUNNEL_PUBLIC_URL)")
	tokens := flag.String("tokens", env("TRITUNNEL_TOKENS", ""), "comma-separated agent tokens (TRITUNNEL_TOKENS)")
	trustProxy := flag.Bool("trust-proxy", envBool("TRITUNNEL_TRUST_PROXY"), "keep X-Forwarded-* from a reverse proxy in front (TRITUNNEL_TRUST_PROXY)")
	insecure := flag.Bool("insecure-no-auth", envBool("TRITUNNEL_INSECURE_NO_AUTH"), "allow agents without a token on a non-loopback address (TRITUNNEL_INSECURE_NO_AUTH)")
	flag.Parse()

	accepted := splitTokens(*tokens)
	if len(accepted) == 0 {
		if !isLoopback(*addr) && !*insecure {
			return fmt.Errorf("refusing to listen on %s without agent tokens: set TRITUNNEL_TOKENS (or -insecure-no-auth)", *addr)
		}
		log.Print("warning: agent authentication is disabled")
	}
	handler, err := server.New(server.Config{PublicURL: *publicURL, Tokens: accepted, TrustProxy: *trustProxy})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv := &http.Server{Addr: *addr, Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		// HTTP Shutdown does not close upgraded agent connections.
		handler.Close()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Print(err)
		}
	}()
	log.Printf("Tritunnel server listening on %s, tunnels at %s", *addr, *publicURL)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-shutdownDone
	return nil
}

func env(name, fallback string) string {
	if value, ok := os.LookupEnv(name); ok {
		return value
	}
	return fallback
}

func envBool(name string) bool {
	value, _ := strconv.ParseBool(os.Getenv(name))
	return value
}

func splitTokens(value string) []string {
	var tokens []string
	for _, token := range strings.Split(value, ",") {
		if token = strings.TrimSpace(token); token != "" {
			tokens = append(tokens, token)
		}
	}
	return tokens
}

func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
