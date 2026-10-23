// Package server handles agent sessions and tunnel creation.
package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"tritunnel/internal/protocol"
)

type Server struct {
	manager *Manager
	domain  string
	mux     *http.ServeMux
	mu      sync.Mutex
	closed  bool
	conns   map[*websocket.Conn]struct{}
}

func New(domain string) *Server {
	s := &Server{manager: newManager(), domain: strings.Trim(domain, "."), mux: http.NewServeMux(), conns: make(map[*websocket.Conn]struct{})}
	s.mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	s.mux.HandleFunc("GET /api/v1/connect", s.connect)
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *Server) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for conn := range s.conns {
		_ = conn.Close()
	}
}

func (s *Server) connect(w http.ResponseWriter, r *http.Request) {
	upgrader := websocket.Upgrader{HandshakeTimeout: 5 * time.Second}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.conns[conn] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
	}()
	conn.SetReadLimit(64 << 10)
	var agentID string
	defer func() { s.manager.unregisterAgent(agentID) }()
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var message protocol.Message
		var response protocol.Message
		if err := json.Unmarshal(data, &message); err != nil {
			response = errorMessage("", "invalid_message", "expected a JSON message")
		} else {
			response = s.handle(message, &agentID)
		}
		if err := conn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
			return
		}
		if err := conn.WriteJSON(response); err != nil {
			return
		}
	}
}

func (s *Server) handle(message protocol.Message, agentID *string) protocol.Message {
	switch message.Type {
	case protocol.Register:
		if *agentID != "" {
			return errorMessage(message.RequestID, "already_registered", "agent is already registered")
		}
		agent := s.manager.registerAgent()
		*agentID = agent.ID
		return newMessage(protocol.RegisterAck, message.RequestID, protocol.RegisterAckPayload{AgentID: agent.ID})
	case protocol.CreateTunnel:
		if *agentID == "" {
			return errorMessage(message.RequestID, "not_registered", "register before creating a tunnel")
		}
		var request protocol.CreateTunnelPayload
		if err := json.Unmarshal(message.Payload, &request); err != nil {
			return errorMessage(message.RequestID, "invalid_payload", "expected a protocol and an integer port")
		}
		tunnel, err := s.manager.createTunnel(*agentID, request)
		if err != nil {
			return errorMessage(message.RequestID, "invalid_tunnel", err.Error())
		}
		return newMessage(protocol.TunnelCreated, message.RequestID, protocol.TunnelCreatedPayload{ID: tunnel.ID, Hostname: tunnel.Subdomain + "." + s.domain})
	case protocol.Ping:
		return newMessage(protocol.Pong, message.RequestID, nil)
	default:
		return errorMessage(message.RequestID, "unknown_type", "unsupported message type")
	}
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
