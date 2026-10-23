// Package protocol defines the JSON messages shared by the client and server.
package protocol

import "encoding/json"

const (
	Register      = "register"
	RegisterAck   = "register_ack"
	CreateTunnel  = "create_tunnel"
	TunnelCreated = "tunnel_created"
	Ping          = "ping"
	Pong          = "pong"
	Error         = "error"
)

type Message struct {
	Type      string          `json:"type"`
	RequestID string          `json:"request_id,omitempty"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

func NewMessage(kind, requestID string, payload any) (Message, error) {
	data, err := json.Marshal(payload)
	return Message{Type: kind, RequestID: requestID, Payload: data}, err
}

type RegisterAckPayload struct {
	AgentID string `json:"agent_id"`
}

type CreateTunnelPayload struct {
	Protocol string `json:"protocol"`
	Port     int    `json:"port"`
}

type TunnelCreatedPayload struct {
	ID       string `json:"id"`
	Hostname string `json:"hostname"`
}

type ErrorPayload struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}
