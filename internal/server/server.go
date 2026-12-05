// Package server accepts agent sessions and routes visitor traffic to them.
package server

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
	"tritunnel/internal/protocol"
	"tritunnel/internal/transport"
)

// registerTimeout bounds how long a new session may stay unregistered.
const registerTimeout = 10 * time.Second

type Config struct {
	// PublicURL is the gateway's public base, such as https://tunnel.example.com.
	// Its host is the base domain; tunnels get <subdomain>.<host>.
	PublicURL string
	// Tokens lists the accepted agent tokens. Empty disables authentication.
	Tokens []string
	// TrustProxy keeps X-Forwarded-* values set by a reverse proxy in front.
	TrustProxy bool
	Logger     *log.Logger
}

type Server struct {
	manager    *Manager
	domain     string // base domain, lowercase, no port
	scheme     string
	port       string // public port, empty for the scheme default
	tokens     [][]byte
	trustProxy bool
	logger     *log.Logger
	mux        *http.ServeMux
	proxy      http.Handler
	transport  *http.Transport

	mu       sync.Mutex
	closed   bool
	sessions map[*yamux.Session]struct{}
}

func New(config Config) (*Server, error) {
	public, err := url.Parse(config.PublicURL)
	if err != nil || (public.Scheme != "http" && public.Scheme != "https") || public.Hostname() == "" || (public.Path != "" && public.Path != "/") {
		return nil, fmt.Errorf("public URL must look like https://tunnel.example.com, got %q", config.PublicURL)
	}
	logger := config.Logger
	if logger == nil {
		logger = log.Default()
	}
	s := &Server{
		manager:    newManager(),
		domain:     strings.ToLower(strings.TrimSuffix(public.Hostname(), ".")),
		scheme:     public.Scheme,
		port:       public.Port(),
		trustProxy: config.TrustProxy,
		logger:     logger,
		mux:        http.NewServeMux(),
		sessions:   make(map[*yamux.Session]struct{}),
	}
	for _, token := range config.Tokens {
		if token = strings.TrimSpace(token); token != "" {
			s.tokens = append(s.tokens, []byte(token))
		}
	}
	s.proxy, s.transport = s.newProxy()
	s.mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	s.mux.HandleFunc("GET /api/v1/connect", s.connect)
	s.mux.HandleFunc("GET /{$}", s.statusPage)
	s.mux.HandleFunc("GET /api/v1/tunnels", s.statusJSON)
	return s, nil
}

// ServeHTTP sends tunnel hostnames to the proxy and everything else to the
// control endpoints, so /health on a tunnel reaches the local application.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if subdomain, ok := s.subdomainOf(r.Host); ok {
		s.serveTunnel(w, r, subdomain)
		return
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) subdomainOf(hostport string) (string, bool) {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	label, ok := strings.CutSuffix(host, "."+s.domain)
	if !ok || label == "" || strings.Contains(label, ".") {
		return "", false
	}
	return label, true
}

func (s *Server) tunnelURL(subdomain string) (hostname, address string) {
	hostname = subdomain + "." + s.domain
	address = s.scheme + "://" + hostname
	if s.port != "" {
		address += ":" + s.port
	}
	return hostname, address
}

func (s *Server) Close() {
	s.mu.Lock()
	s.closed = true
	sessions := make([]*yamux.Session, 0, len(s.sessions))
	for session := range s.sessions {
		sessions = append(sessions, session)
	}
	s.mu.Unlock()
	for _, session := range sessions {
		_ = session.Close()
	}
	s.transport.CloseIdleConnections()
}

// authorized checks the agent token sent as "Authorization: Bearer <token>".
func (s *Server) authorized(r *http.Request) bool {
	if len(s.tokens) == 0 {
		return true
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && s.validToken(token)
}

func (s *Server) validToken(token string) bool {
	match := 0
	for _, accepted := range s.tokens {
		match |= subtle.ConstantTimeCompare([]byte(token), accepted)
	}
	return match == 1
}

func (s *Server) connect(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		http.Error(w, "invalid or missing agent token", http.StatusUnauthorized)
		return
	}
	upgrader := websocket.Upgrader{HandshakeTimeout: 5 * time.Second}
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	session, err := yamux.Server(transport.NewConn(ws), transport.Config())
	if err != nil {
		_ = ws.Close()
		return
	}
	defer session.Close()
	if !s.track(session) {
		return
	}
	defer s.untrack(session)
	control, err := acceptControl(session)
	if err != nil {
		return
	}
	defer control.Close()
	// Agents never open other streams: refuse them so they cannot pile up.
	go func() {
		for {
			stream, err := session.AcceptStream()
			if err != nil {
				return
			}
			_ = stream.Close()
		}
	}()
	var agentID string
	defer func() {
		if agentID != "" {
			s.manager.unregisterAgent(agentID)
			s.transport.CloseIdleConnections()
			s.logger.Printf("agent %s disconnected", agentID)
		}
	}()
	decoder := json.NewDecoder(control)
	encoder := json.NewEncoder(control)
	_ = control.SetReadDeadline(time.Now().Add(registerTimeout))
	for {
		var message protocol.Message
		var response protocol.Message
		if err := decoder.Decode(&message); err != nil {
			var syntax *json.SyntaxError
			var typeErr *json.UnmarshalTypeError
			if !errors.As(err, &syntax) && !errors.As(err, &typeErr) {
				return
			}
			// The stream position is unknown after a syntax error: reply, then stop.
			_ = encoder.Encode(errorMessage("", protocol.CodeInvalidMessage, "expected a JSON message"))
			return
		}
		wasRegistered := agentID != ""
		response = s.handle(message, session, &agentID)
		if !wasRegistered && agentID != "" {
			_ = control.SetReadDeadline(time.Time{})
			s.logger.Printf("agent %s connected from %s", agentID, r.RemoteAddr)
		}
		_ = control.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if err := encoder.Encode(response); err != nil {
			return
		}
	}
}

func acceptControl(session *yamux.Session) (*yamux.Stream, error) {
	type result struct {
		stream *yamux.Stream
		err    error
	}
	accepted := make(chan result, 1)
	go func() {
		stream, err := session.AcceptStream()
		accepted <- result{stream, err}
	}()
	select {
	case got := <-accepted:
		return got.stream, got.err
	case <-time.After(registerTimeout):
		_ = session.Close()
		return nil, errors.New("agent did not open a control stream")
	}
}

func (s *Server) track(session *yamux.Session) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.sessions[session] = struct{}{}
	return true
}

func (s *Server) untrack(session *yamux.Session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, session)
}

func (s *Server) handle(message protocol.Message, session *yamux.Session, agentID *string) protocol.Message {
	switch message.Type {
	case protocol.Register:
		if *agentID != "" {
			return errorMessage(message.RequestID, protocol.CodeAlreadyRegistered, "agent is already registered")
		}
		agent := s.manager.registerAgent(session)
		*agentID = agent.ID
		return newMessage(protocol.RegisterAck, message.RequestID, protocol.RegisterAckPayload{AgentID: agent.ID})
	case protocol.CreateTunnel:
		if *agentID == "" {
			return errorMessage(message.RequestID, protocol.CodeNotRegistered, "register before creating a tunnel")
		}
		var request protocol.CreateTunnelPayload
		if err := json.Unmarshal(message.Payload, &request); err != nil {
			return errorMessage(message.RequestID, protocol.CodeInvalidPayload, "expected a protocol and an integer port")
		}
		tunnel, err := s.manager.createTunnel(*agentID, request)
		if err != nil {
			return tunnelErrorMessage(message.RequestID, err)
		}
		hostname, address := s.tunnelURL(tunnel.Subdomain)
		s.logger.Printf("tunnel %s ready for agent %s", hostname, *agentID)
		return newMessage(protocol.TunnelCreated, message.RequestID, protocol.TunnelCreatedPayload{ID: tunnel.ID, Subdomain: tunnel.Subdomain, Hostname: hostname, URL: address})
	case protocol.CloseTunnel:
		if *agentID == "" {
			return errorMessage(message.RequestID, protocol.CodeNotRegistered, "register before closing a tunnel")
		}
		var request protocol.CloseTunnelPayload
		if err := json.Unmarshal(message.Payload, &request); err != nil {
			return errorMessage(message.RequestID, protocol.CodeInvalidPayload, "expected a tunnel id")
		}
		if err := s.manager.closeTunnel(*agentID, request.ID); err != nil {
			return tunnelErrorMessage(message.RequestID, err)
		}
		return newMessage(protocol.TunnelClosed, message.RequestID, request)
	default:
		return errorMessage(message.RequestID, protocol.CodeUnknownType, "unsupported message type")
	}
}

func tunnelErrorMessage(requestID string, err error) protocol.Message {
	var failure *tunnelError
	if errors.As(err, &failure) {
		return errorMessage(requestID, failure.code, failure.message)
	}
	return errorMessage(requestID, protocol.CodeInvalidTunnel, err.Error())
}

func errorMessage(requestID, code, message string) protocol.Message {
	return newMessage(protocol.Error, requestID, protocol.ErrorPayload{Code: code, Message: message})
}

func newMessage(kind, requestID string, payload any) protocol.Message {
	// Only concrete JSON-safe payload structs from this package reach this helper.
	message, err := protocol.NewMessage(kind, requestID, payload)
	if err != nil {
		panic(err)
	}
	return message
}
