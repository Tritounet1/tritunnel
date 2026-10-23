package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"tritunnel/internal/protocol"
)

func TestConnectURL(t *testing.T) {
	for _, address := range []string{"localhost:8080", "http://localhost:8080/", "ws://localhost:8080/api/v1/connect"} {
		got, err := connectURL(address)
		if err != nil || got != "ws://localhost:8080/api/v1/connect" {
			t.Fatalf("%q: %q, %v", address, got, err)
		}
	}
	got, err := connectURL("https://gateway.example.test")
	if err != nil || got != "wss://gateway.example.test/api/v1/connect" {
		t.Fatalf("HTTPS conversion: %q, %v", got, err)
	}
	for _, address := range []string{"", "ftp://example.test", "http://", "http://example.test/wrong"} {
		if _, err := connectURL(address); err == nil {
			t.Fatalf("accepted %q", address)
		}
	}
}

func TestClientReportsGatewayErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		var message protocol.Message
		if err := conn.ReadJSON(&message); err != nil {
			t.Error(err)
			return
		}
		response, err := protocol.NewMessage(protocol.Error, message.RequestID, protocol.ErrorPayload{Code: "registration_refused", Message: "registration refused"})
		if err != nil {
			t.Error(err)
			return
		}
		if err := conn.WriteJSON(response); err != nil {
			t.Error(err)
		}
	}))
	defer srv.Close()
	err := Run(context.Background(), Config{Server: srv.URL, Port: 3000}, nil)
	if err == nil || !strings.Contains(err.Error(), "registration refused") {
		t.Fatalf("expected gateway error, got %v", err)
	}
}

func TestCLIRejectsInvalidPorts(t *testing.T) {
	for _, args := range [][]string{{"http"}, {"http", "abc"}, {"http", "0"}, {"http", "65536"}, {"http", "3000", "4000"}} {
		if err := RunCLI(context.Background(), append([]string{"tritunnel"}, args...)); err == nil {
			t.Fatalf("accepted args %v", args)
		}
	}
}
