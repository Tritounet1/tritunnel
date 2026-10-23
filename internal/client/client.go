// Package client connects to the gateway and requests an HTTP tunnel.
package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"tritunnel/internal/protocol"
)

type Config struct {
	Server string
	Port   int
}

// Run keeps the session alive until cancellation or a connection failure.
// onCreated runs once the gateway has acknowledged tunnel creation.
func Run(ctx context.Context, config Config, onCreated func(protocol.TunnelCreatedPayload)) error {
	if config.Port < 1 || config.Port > 65535 {
		return errors.New("port must be between 1 and 65535")
	}
	endpoint, err := connectURL(config.Server)
	if err != nil {
		return err
	}
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	conn, response, err := dialer.DialContext(ctx, endpoint, nil)
	if err != nil {
		if response != nil {
			_ = response.Body.Close()
		}
		return fmt.Errorf("connect: %w", err)
	}
	defer conn.Close()
	conn.SetReadLimit(64 << 10)
	stopClose := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopClose()
	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return err
	}
	if _, err := exchange[protocol.RegisterAckPayload](conn, protocol.Register, protocol.RegisterAck, struct{}{}); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	tunnel, err := exchange[protocol.TunnelCreatedPayload](conn, protocol.CreateTunnel, protocol.TunnelCreated, protocol.CreateTunnelPayload{Protocol: "http", Port: config.Port})
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		return err
	}
	if onCreated != nil {
		onCreated(tunnel)
	}
	for {
		var message protocol.Message
		if err := conn.ReadJSON(&message); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("connection closed: %w", err)
		}
		if message.Type == protocol.Ping {
			if err := writeMessage(conn, protocol.Pong, message.RequestID, nil); err != nil {
				return err
			}
		}
	}
}

func exchange[T any](conn *websocket.Conn, kind, expected string, payload any) (T, error) {
	var result T
	requestID := uuid.NewString()
	if err := writeMessage(conn, kind, requestID, payload); err != nil {
		return result, err
	}
	var response protocol.Message
	if err := conn.ReadJSON(&response); err != nil {
		return result, fmt.Errorf("%s: %w", kind, err)
	}
	if response.RequestID != requestID {
		return result, fmt.Errorf("%s: unexpected request_id", kind)
	}
	if response.Type == protocol.Error {
		var failure protocol.ErrorPayload
		if err := json.Unmarshal(response.Payload, &failure); err != nil {
			return result, fmt.Errorf("%s: invalid error payload: %w", kind, err)
		}
		return result, fmt.Errorf("%s: %s (%s)", kind, failure.Message, failure.Code)
	}
	if response.Type != expected {
		return result, fmt.Errorf("%s: expected %s, received %s", kind, expected, response.Type)
	}
	if err := json.Unmarshal(response.Payload, &result); err != nil {
		return result, fmt.Errorf("%s: invalid payload: %w", kind, err)
	}
	return result, nil
}

func writeMessage(conn *websocket.Conn, kind, requestID string, payload any) error {
	message, err := protocol.NewMessage(kind, requestID, payload)
	if err != nil {
		return err
	}
	if err := conn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	return conn.WriteJSON(message)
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
