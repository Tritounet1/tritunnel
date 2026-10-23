package server

import (
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
	"tritunnel/internal/protocol"
)

type Agent struct {
	ID          string
	ConnectedAt time.Time
}

type Tunnel struct {
	ID        string
	Subdomain string
	AgentID   string
	Protocol  string
	Port      int
}

// Manager owns active agents and tunnels. Connections belong to the server.
type Manager struct {
	mu      sync.RWMutex
	agents  map[string]Agent
	tunnels map[string]Tunnel
}

func newManager() *Manager {
	return &Manager{agents: make(map[string]Agent), tunnels: make(map[string]Tunnel)}
}

func (m *Manager) registerAgent() Agent {
	m.mu.Lock()
	defer m.mu.Unlock()
	agent := Agent{ID: uuid.NewString(), ConnectedAt: time.Now()}
	m.agents[agent.ID] = agent
	return agent
}

func (m *Manager) unregisterAgent(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.agents, id)
	for tunnelID, tunnel := range m.tunnels {
		if tunnel.AgentID == id {
			delete(m.tunnels, tunnelID)
		}
	}
}

func (m *Manager) createTunnel(agentID string, request protocol.CreateTunnelPayload) (Tunnel, error) {
	if request.Protocol != "http" {
		return Tunnel{}, errors.New("only the http protocol is supported")
	}
	if request.Port < 1 || request.Port > 65535 {
		return Tunnel{}, errors.New("port must be between 1 and 65535")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.agents[agentID]; !ok {
		return Tunnel{}, errors.New("agent is not registered")
	}
	id := uuid.NewString()
	tunnel := Tunnel{ID: "tun_" + id, Subdomain: id, AgentID: agentID, Protocol: request.Protocol, Port: request.Port}
	m.tunnels[tunnel.ID] = tunnel
	return tunnel, nil
}
