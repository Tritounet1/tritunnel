package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"tritunnel/internal/client"
	"tritunnel/internal/protocol"
)

func testServer(t *testing.T) (*Server, string) {
	t.Helper()
	s := New("tunnel.example.test")
	httpServer := httptest.NewServer(s)
	t.Cleanup(func() { s.Close(); httpServer.Close() })
	return s, httpServer.URL
}

func connect(t *testing.T, address string) *websocket.Conn {
	t.Helper()
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(address, "http")+"/api/v1/connect", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return c
}

func exchange(t *testing.T, c *websocket.Conn, kind string, payload any) protocol.Message {
	t.Helper()
	message, err := protocol.NewMessage(kind, "test-request", payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.WriteJSON(message); err != nil {
		t.Fatal(err)
	}
	var response protocol.Message
	if err := c.ReadJSON(&response); err != nil {
		t.Fatal(err)
	}
	if response.RequestID != message.RequestID {
		t.Fatalf("request_id = %q, want %q", response.RequestID, message.RequestID)
	}
	return response
}

func expectError(t *testing.T, response protocol.Message, code string) {
	t.Helper()
	var failure protocol.ErrorPayload
	if err := json.Unmarshal(response.Payload, &failure); err != nil {
		t.Fatal(err)
	}
	if response.Type != protocol.Error || failure.Code != code {
		t.Fatalf("got %+v, payload %+v; want error %q", response, failure, code)
	}
}

func TestProtocolValidation(t *testing.T) {
	s, address := testServer(t)
	c := connect(t, address)
	valid := protocol.CreateTunnelPayload{Protocol: "http", Port: 3000}
	expectError(t, exchange(t, c, protocol.CreateTunnel, valid), "not_registered")
	if response := exchange(t, c, protocol.Register, nil); response.Type != protocol.RegisterAck {
		t.Fatalf("registration: %+v", response)
	}
	expectError(t, exchange(t, c, protocol.Register, nil), "already_registered")
	for _, request := range []protocol.CreateTunnelPayload{
		{Protocol: "tcp", Port: 3000}, {Protocol: "http", Port: 0},
		{Protocol: "http", Port: -1}, {Protocol: "http", Port: 65536},
	} {
		expectError(t, exchange(t, c, protocol.CreateTunnel, request), "invalid_tunnel")
	}
	expectError(t, exchange(t, c, protocol.CreateTunnel, map[string]any{"port": "abc"}), "invalid_payload")
	expectError(t, exchange(t, c, "unknown", nil), "unknown_type")
	if err := c.WriteMessage(websocket.TextMessage, []byte("not JSON")); err != nil {
		t.Fatal(err)
	}
	var malformed protocol.Message
	if err := c.ReadJSON(&malformed); err != nil {
		t.Fatal(err)
	}
	expectError(t, malformed, "invalid_message")
	// A bad message must not kill the session or create a tunnel.
	s.manager.mu.RLock()
	count := len(s.manager.tunnels)
	s.manager.mu.RUnlock()
	if count != 0 {
		t.Fatalf("invalid requests created %d tunnels", count)
	}
	response := exchange(t, c, protocol.CreateTunnel, valid)
	if response.Type != protocol.TunnelCreated {
		t.Fatalf("creation after errors: %+v", response)
	}
	if response := exchange(t, c, protocol.Ping, nil); response.Type != protocol.Pong {
		t.Fatalf("ping: %+v", response)
	}
}

func TestClientsCreateIndependentTunnelsAndCleanUp(t *testing.T) {
	s, address := testServer(t)
	const clients = 8
	created := make(chan protocol.TunnelCreatedPayload, clients)
	results := make(chan error, clients)
	cancels := make([]context.CancelFunc, clients)
	for i := range cancels {
		ctx, cancel := context.WithCancel(context.Background())
		cancels[i] = cancel
		t.Cleanup(cancel)
		go func(port int) {
			results <- client.Run(ctx, client.Config{Server: address, Port: port}, func(tunnel protocol.TunnelCreatedPayload) { created <- tunnel })
		}(3000 + i)
	}
	seen := make(map[string]bool)
	for range clients {
		select {
		case tunnel := <-created:
			if tunnel.ID == "" || seen[tunnel.Hostname] || !strings.HasSuffix(tunnel.Hostname, ".tunnel.example.test") {
				t.Fatalf("invalid or duplicate tunnel: %+v", tunnel)
			}
			seen[tunnel.Hostname] = true
		case err := <-results:
			t.Fatalf("client exited before creation: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for tunnel creation")
		}
	}
	s.manager.mu.RLock()
	agents, tunnels := len(s.manager.agents), len(s.manager.tunnels)
	ports := make(map[int]bool)
	for _, tunnel := range s.manager.tunnels {
		ports[tunnel.Port] = true
		if _, ok := s.manager.agents[tunnel.AgentID]; !ok {
			t.Errorf("tunnel has no owner: %+v", tunnel)
		}
	}
	s.manager.mu.RUnlock()
	if agents != clients || tunnels != clients || len(ports) != clients {
		t.Fatalf("agents=%d tunnels=%d distinct ports=%d", agents, tunnels, len(ports))
	}
	// Disconnect one client: other sessions must survive.
	cancels[0]()
	waitCounts(t, s, clients-1, clients-1)
	for _, cancel := range cancels[1:] {
		cancel()
	}
	for range clients {
		select {
		case err := <-results:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("client did not stop after cancellation")
		}
	}
	waitCounts(t, s, 0, 0)
}

func waitCounts(t *testing.T, s *Server, agents, tunnels int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s.manager.mu.RLock()
		match := len(s.manager.agents) == agents && len(s.manager.tunnels) == tunnels
		s.manager.mu.RUnlock()
		if match {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("expected %d agents and %d tunnels after disconnect", agents, tunnels)
}

func TestHealthAndShutdown(t *testing.T) {
	s, address := testServer(t)
	response, err := http.Get(address + "/health")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var body struct{ Status string }
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || body.Status != "ok" {
		t.Fatalf("health: %d %+v", response.StatusCode, body)
	}
	c := connect(t, address)
	exchange(t, c, protocol.Register, nil)
	exchange(t, c, protocol.CreateTunnel, protocol.CreateTunnelPayload{Protocol: "http", Port: 3000})
	s.Close()
	if _, _, err := c.ReadMessage(); err == nil {
		t.Fatal("shutdown left the WebSocket open")
	}
	waitCounts(t, s, 0, 0)
}

func TestCLIConnectsToConfiguredGateway(t *testing.T) {
	for _, flag := range []string{"--server", "--addr"} {
		t.Run(flag, func(t *testing.T) {
			s, address := testServer(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := make(chan error, 1)
			go func() {
				result <- client.RunCLI(ctx, []string{"tritunnel", flag, address, "http", "4321"})
			}()
			waitCounts(t, s, 1, 1)
			cancel()
			select {
			case err := <-result:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("CLI did not stop after cancellation")
			}
			waitCounts(t, s, 0, 0)
		})
	}
}
