package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"time"

	"tritunnel/internal/protocol"
)

type tunnelKey struct{}

// serveTunnel forwards one visitor request through the agent that owns subdomain.
func (s *Server) serveTunnel(w http.ResponseWriter, r *http.Request, subdomain string) {
	tunnel, _, ok := s.manager.route(subdomain)
	if !ok {
		hostname, _ := s.tunnelURL(subdomain)
		writePage(w, http.StatusNotFound, "Tunnel not found", fmt.Sprintf("No tunnel is connected for %s.", hostname))
		return
	}
	if tunnel.Protected() {
		_, password, ok := r.BasicAuth()
		if !ok || !tunnel.checkPassword(password) {
			hostname, _ := s.tunnelURL(subdomain)
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Basic realm=%q, charset="UTF-8"`, hostname))
			writePage(w, http.StatusUnauthorized, "Password required", "This site is protected. Reload the page and enter its password (any user name).")
			return
		}
		// The password was for the gateway: the local application never sees it.
		r = r.Clone(r.Context())
		r.Header.Del("Authorization")
	}
	tunnel.countRequest()
	s.proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), tunnelKey{}, tunnel)))
}

// newProxy builds a reverse proxy whose connections are yamux streams. The
// outbound URL host is the tunnel ID, which keeps one connection pool per tunnel.
func (s *Server) newProxy() (http.Handler, *http.Transport) {
	transport := &http.Transport{
		DialContext:         s.dialTunnel,
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     90 * time.Second,
		DisableCompression:  true,
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			tunnel := pr.In.Context().Value(tunnelKey{}).(Tunnel)
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = tunnel.ID
			pr.Out.Host = tunnel.HostHeader()
			if s.trustProxy {
				// Rewrite strips inbound X-Forwarded-*; keep the proxy's chain.
				pr.Out.Header["X-Forwarded-For"] = pr.In.Header["X-Forwarded-For"]
			}
			pr.SetXForwarded()
			if proto := pr.In.Header.Get("X-Forwarded-Proto"); s.trustProxy && proto != "" {
				pr.Out.Header.Set("X-Forwarded-Proto", proto)
			}
		},
		Transport: transport,
		ErrorLog:  log.New(io.Discard, "", 0),
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			writePage(w, http.StatusBadGateway, "Tunnel unavailable", "The tunnel's agent could not be reached. It may have just disconnected.")
		},
	}
	return proxy, transport
}

func (s *Server) dialTunnel(ctx context.Context, network, address string) (net.Conn, error) {
	tunnelID, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	_, session, ok := s.manager.tunnel(tunnelID)
	if !ok {
		return nil, errTunnelGone
	}
	stream, err := session.Open()
	if err != nil {
		return nil, err
	}
	header, _ := json.Marshal(protocol.StreamHeader{TunnelID: tunnelID})
	if deadline, ok := ctx.Deadline(); ok {
		_ = stream.SetWriteDeadline(deadline)
	}
	if _, err := stream.Write(append(header, '\n')); err != nil {
		_ = stream.Close()
		return nil, err
	}
	_ = stream.SetWriteDeadline(time.Time{})
	return stream, nil
}

func writePage(w http.ResponseWriter, status int, title, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<!DOCTYPE html><html lang="en"><head><meta charset="utf-8"><title>%[1]d %[2]s</title>
<style>body{font-family:system-ui,sans-serif;max-width:36rem;margin:15vh auto;padding:0 1rem;color:#222}h1{font-size:1.4rem}p{color:#555}</style>
</head><body><h1>%[1]d · %[2]s</h1><p>%[3]s</p><p><small>Tritunnel</small></p></body></html>`, status, html.EscapeString(title), html.EscapeString(message))
}
