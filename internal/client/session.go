// Package client connects to the gateway and exposes local services.
package client

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
	"tritunnel/internal/protocol"
	"tritunnel/internal/transport"
)

// Options locate and authenticate the gateway.
type Options struct {
	Server string
	Token  string
}

// TunnelSpec describes a local service to expose.
type TunnelSpec struct {
	Port      int
	Host      string // defaults to localhost
	Subdomain string // empty for a random name
	// Password, when set, makes visitors log in with HTTP Basic auth
	// (any user name) before they reach the service.
	Password string
}

func (s TunnelSpec) target() string {
	host := s.Host
	if host == "" {
		host = "localhost"
	}
	return net.JoinHostPort(host, strconv.Itoa(s.Port))
}

// Tunnel is an active tunnel as the gateway reported it.
type Tunnel struct {
	ID        string `json:"id"`
	Subdomain string `json:"subdomain"`
	URL       string `json:"url"`
	Target    string `json:"target"`
	Protected bool   `json:"protected"`
}

// GatewayError is an error reported by the gateway, with its protocol code.
type GatewayError struct {
	Code    string
	Message string
}

func (e *GatewayError) Error() string { return fmt.Sprintf("%s (%s)", e.Message, e.Code) }

// ErrUnauthorized means the gateway refused the token: retrying cannot help.
var ErrUnauthorized = errors.New("the gateway refused the agent token")

// Session is one authenticated connection to the gateway. It can hold many
// tunnels. It ends when the connection drops; Supervisor reconnects.
type Session struct {
	mux     *yamux.Session
	control net.Conn
	decoder *json.Decoder
	encoder *json.Encoder
	request sync.Mutex // one control exchange at a time

	mu       sync.RWMutex
	tunnels  map[string]Tunnel
	activity map[string]*activity // by tunnel ID
}

// activity records when a visitor last sent data through a tunnel. Open
// but silent connections (such as pooled keep-alive ones) do not count.
type activity struct {
	last atomic.Int64 // Unix nanoseconds, 0 before the first visit
}

type activityReader struct {
	r        io.Reader
	activity *activity
}

func (a activityReader) Read(p []byte) (int, error) {
	n, err := a.r.Read(p)
	if n > 0 {
		a.activity.last.Store(time.Now().UnixNano())
	}
	return n, err
}

// Dial connects, registers and starts relaying gateway streams.
func Dial(ctx context.Context, options Options) (*Session, error) {
	endpoint, err := connectURL(options.Server)
	if err != nil {
		return nil, err
	}
	header := http.Header{}
	if options.Token != "" {
		header.Set("Authorization", "Bearer "+options.Token)
	}
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second, Proxy: http.ProxyFromEnvironment}
	ws, response, err := dialer.DialContext(ctx, endpoint, header)
	if err != nil {
		if response != nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusUnauthorized {
				return nil, ErrUnauthorized
			}
		}
		return nil, fmt.Errorf("connect to %s: %w", endpoint, err)
	}
	mux, err := yamux.Client(transport.NewConn(ws), transport.Config())
	if err != nil {
		_ = ws.Close()
		return nil, err
	}
	control, err := mux.Open()
	if err != nil {
		_ = mux.Close()
		return nil, err
	}
	s := &Session{mux: mux, control: control, decoder: json.NewDecoder(control), encoder: json.NewEncoder(control), tunnels: make(map[string]Tunnel), activity: make(map[string]*activity)}
	stop := context.AfterFunc(ctx, func() { _ = mux.Close() })
	defer stop()
	if _, err := exchange[protocol.RegisterAckPayload](s, protocol.Register, protocol.RegisterAck, struct{}{}); err != nil {
		_ = mux.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	go s.serve()
	return s, nil
}

// Expose asks the gateway for a tunnel to spec's local service.
func (s *Session) Expose(ctx context.Context, spec TunnelSpec) (Tunnel, error) {
	if spec.Port < 1 || spec.Port > 65535 {
		return Tunnel{}, errors.New("port must be between 1 and 65535")
	}
	stop := context.AfterFunc(ctx, func() { _ = s.control.SetDeadline(time.Now()) })
	defer stop()
	created, err := exchange[protocol.TunnelCreatedPayload](s, protocol.CreateTunnel, protocol.TunnelCreated,
		protocol.CreateTunnelPayload{Protocol: "http", Port: spec.Port, Host: spec.Host, Subdomain: spec.Subdomain, Password: spec.Password})
	if err != nil {
		if ctx.Err() != nil {
			_ = s.Close()
			return Tunnel{}, ctx.Err()
		}
		return Tunnel{}, err
	}
	tunnel := Tunnel{ID: created.ID, Subdomain: created.Subdomain, URL: created.URL, Target: spec.target(), Protected: spec.Password != ""}
	s.mu.Lock()
	s.tunnels[tunnel.ID] = tunnel
	s.activity[tunnel.ID] = &activity{}
	s.mu.Unlock()
	return tunnel, nil
}

// CloseTunnel removes one tunnel; the session stays open.
func (s *Session) CloseTunnel(ctx context.Context, id string) error {
	stop := context.AfterFunc(ctx, func() { _ = s.control.SetDeadline(time.Now()) })
	defer stop()
	if _, err := exchange[protocol.CloseTunnelPayload](s, protocol.CloseTunnel, protocol.TunnelClosed, protocol.CloseTunnelPayload{ID: id}); err != nil {
		if ctx.Err() != nil {
			_ = s.Close()
			return ctx.Err()
		}
		return err
	}
	s.mu.Lock()
	delete(s.tunnels, id)
	delete(s.activity, id)
	s.mu.Unlock()
	return nil
}

// LastVisit reports when a visitor last sent data through a tunnel
// (zero before the first visit).
func (s *Session) LastVisit(id string) time.Time {
	s.mu.RLock()
	a := s.activity[id]
	s.mu.RUnlock()
	if a == nil {
		return time.Time{}
	}
	if last := a.last.Load(); last != 0 {
		return time.Unix(0, last)
	}
	return time.Time{}
}

// Done is closed when the connection to the gateway ends.
func (s *Session) Done() <-chan struct{} { return s.mux.CloseChan() }

// Close ends the session and every tunnel it holds.
func (s *Session) Close() error { return s.mux.Close() }

func exchange[T any](s *Session, kind, expected string, payload any) (T, error) {
	var result T
	s.request.Lock()
	defer s.request.Unlock()
	message, err := protocol.NewMessage(kind, uuid.NewString(), payload)
	if err != nil {
		return result, err
	}
	if err := s.control.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
		return result, err
	}
	defer s.control.SetDeadline(time.Time{})
	if err := s.encoder.Encode(message); err != nil {
		return result, fmt.Errorf("%s: %w", kind, err)
	}
	var response protocol.Message
	if err := s.decoder.Decode(&response); err != nil {
		// The control stream is out of step after a failed read.
		_ = s.mux.Close()
		return result, fmt.Errorf("%s: %w", kind, err)
	}
	if response.RequestID != message.RequestID {
		_ = s.mux.Close()
		return result, fmt.Errorf("%s: unexpected request_id", kind)
	}
	if response.Type == protocol.Error {
		var failure protocol.ErrorPayload
		if err := json.Unmarshal(response.Payload, &failure); err != nil {
			return result, fmt.Errorf("%s: invalid error payload: %w", kind, err)
		}
		return result, &GatewayError{Code: failure.Code, Message: failure.Message}
	}
	if response.Type != expected {
		return result, fmt.Errorf("%s: expected %s, received %s", kind, expected, response.Type)
	}
	if err := json.Unmarshal(response.Payload, &result); err != nil {
		return result, fmt.Errorf("%s: invalid payload: %w", kind, err)
	}
	return result, nil
}

// serve relays every stream the gateway opens to the tunnel's local target.
func (s *Session) serve() {
	for {
		stream, err := s.mux.AcceptStream()
		if err != nil {
			return
		}
		go s.relay(stream)
	}
}

func (s *Session) relay(stream net.Conn) {
	defer stream.Close()
	reader := bufio.NewReader(stream)
	_ = stream.SetReadDeadline(time.Now().Add(15 * time.Second))
	line, err := reader.ReadBytes('\n')
	if err != nil {
		return
	}
	_ = stream.SetReadDeadline(time.Time{})
	var header protocol.StreamHeader
	if err := json.Unmarshal(line, &header); err != nil {
		return
	}
	s.mu.RLock()
	tunnel, ok := s.tunnels[header.TunnelID]
	visits := s.activity[header.TunnelID]
	s.mu.RUnlock()
	if !ok {
		writeBadGateway(stream, "This tunnel is closing.")
		return
	}
	local, err := net.DialTimeout("tcp", tunnel.Target, 5*time.Second)
	if err != nil {
		writeBadGateway(stream, fmt.Sprintf("Nothing answered on %s. Start the local service, then reload.", tunnel.Target))
		return
	}
	defer local.Close()
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(local, activityReader{reader, visits})
		_ = local.Close()
		close(done)
	}()
	_, _ = io.Copy(stream, local)
	_ = stream.Close()
	<-done
}

func writeBadGateway(w io.Writer, message string) {
	body := "<!DOCTYPE html><html lang=\"en\"><head><meta charset=\"utf-8\"><title>502 Local service unreachable</title></head>" +
		"<body style=\"font-family:system-ui,sans-serif;max-width:36rem;margin:15vh auto;padding:0 1rem\"><h1>502 · Local service unreachable</h1><p>" +
		htmlEscape(message) + "</p><p><small>Tritunnel</small></p></body></html>"
	fmt.Fprintf(w, "HTTP/1.1 502 Bad Gateway\r\nContent-Type: text/html; charset=utf-8\r\nCache-Control: no-store\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
}

func htmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(s)
}

func connectURL(address string) (string, error) {
	if !strings.Contains(address, "://") {
		address = "ws://" + address
	}
	u, err := url.Parse(address)
	if err != nil {
		return "", fmt.Errorf("invalid server URL: %w", err)
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", errors.New("server URL must use http, https, ws or wss")
	}
	if u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/" && u.Path != "/api/v1/connect") {
		return "", errors.New("server URL must contain a host and optionally /api/v1/connect")
	}
	u.Path = "/api/v1/connect"
	return u.String(), nil
}
