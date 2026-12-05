// Package protocol defines the JSON messages shared by the client and server.
//
// Control messages travel on the first yamux stream, one JSON value after
// another. Every visitor connection uses its own stream, which starts with a
// StreamHeader line followed by the raw HTTP bytes.
package protocol

import "encoding/json"

const (
	Register      = "register"
	RegisterAck   = "register_ack"
	CreateTunnel  = "create_tunnel"
	TunnelCreated = "tunnel_created"
	CloseTunnel   = "close_tunnel"
	TunnelClosed  = "tunnel_closed"
	Error         = "error"
)

// Error codes sent in ErrorPayload.Code.
const (
	CodeInvalidMessage    = "invalid_message"
	CodeAlreadyRegistered = "already_registered"
	CodeNotRegistered     = "not_registered"
	CodeInvalidPayload    = "invalid_payload"
	CodeInvalidTunnel     = "invalid_tunnel"
	CodeSubdomainTaken    = "subdomain_taken"
	CodeUnknownTunnel     = "unknown_tunnel"
	CodeUnknownType       = "unknown_type"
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
	// Host is the local host the agent forwards to. The gateway uses
	// Host:Port as the Host header seen by the local service.
	Host string `json:"host,omitempty"`
	// Subdomain asks for a fixed name. Empty means a random one.
	Subdomain string `json:"subdomain,omitempty"`
	// Password, when set, makes the gateway require HTTP Basic auth with
	// this password (any user name) before visitors reach the tunnel.
	Password string `json:"password,omitempty"`
}

type TunnelCreatedPayload struct {
	ID        string `json:"id"`
	Subdomain string `json:"subdomain"`
	Hostname  string `json:"hostname"`
	URL       string `json:"url"`
}

type CloseTunnelPayload struct {
	ID string `json:"id"`
}

type ErrorPayload struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// StreamHeader is the first line of every stream the gateway opens.
type StreamHeader struct {
	TunnelID string `json:"tunnel_id"`
}
