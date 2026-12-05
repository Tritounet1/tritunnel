package server

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/yamux"
	"tritunnel/internal/protocol"
)

type Agent struct {
	ID          string
	ConnectedAt time.Time
	session     *yamux.Session
}

type Tunnel struct {
	ID        string
	Subdomain string
	AgentID   string
	Protocol  string
	Host      string
	Port      int
	CreatedAt time.Time

	passwordHash []byte // SHA-256 of the visitor password, nil when public
	stats        *tunnelStats
}

type tunnelStats struct {
	requests    atomic.Int64
	lastRequest atomic.Int64 // Unix nanoseconds, 0 before the first request
}

// Protected reports whether visitors must give a password.
func (t Tunnel) Protected() bool { return t.passwordHash != nil }

// checkPassword compares in constant time; it is true for public tunnels.
func (t Tunnel) checkPassword(password string) bool {
	if t.passwordHash == nil {
		return true
	}
	sum := sha256.Sum256([]byte(password))
	return subtle.ConstantTimeCompare(sum[:], t.passwordHash) == 1
}

func (t Tunnel) countRequest() {
	t.stats.requests.Add(1)
	t.stats.lastRequest.Store(time.Now().UnixNano())
}

// TunnelInfo is a tunnel as the status page and API show it.
type TunnelInfo struct {
	Subdomain   string     `json:"subdomain"`
	URL         string     `json:"url"`
	Target      string     `json:"target"`
	Protected   bool       `json:"protected"`
	AgentID     string     `json:"agent_id"`
	CreatedAt   time.Time  `json:"created_at"`
	Requests    int64      `json:"requests"`
	LastRequest *time.Time `json:"last_request,omitempty"`
}

// HostHeader is the Host the local service receives. Development servers
// such as Vite reject unknown hosts, so the public name is not passed on.
func (t Tunnel) HostHeader() string {
	if t.Host == "localhost" || t.Host == "127.0.0.1" || t.Host == "::1" {
		return fmt.Sprintf("localhost:%d", t.Port)
	}
	return net.JoinHostPort(t.Host, fmt.Sprint(t.Port))
}

// tunnelError carries the protocol error code returned to the agent.
type tunnelError struct{ code, message string }

func (e *tunnelError) Error() string { return e.message }

func invalidTunnel(message string) error {
	return &tunnelError{protocol.CodeInvalidTunnel, message}
}

// minPasswordLength keeps visitor passwords out of quick guessing range.
const minPasswordLength = 8

var (
	subdomainPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	hostPattern      = regexp.MustCompile(`^[A-Za-z0-9.:-]{1,253}$`)
)

// Manager owns active agents and tunnels. It never does network I/O while
// holding its lock: callers copy the session out and use it afterwards.
type Manager struct {
	mu          sync.RWMutex
	agents      map[string]Agent
	tunnels     map[string]Tunnel
	bySubdomain map[string]string
}

func newManager() *Manager {
	return &Manager{agents: make(map[string]Agent), tunnels: make(map[string]Tunnel), bySubdomain: make(map[string]string)}
}

func (m *Manager) registerAgent(session *yamux.Session) Agent {
	m.mu.Lock()
	defer m.mu.Unlock()
	agent := Agent{ID: uuid.NewString(), ConnectedAt: time.Now(), session: session}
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
			delete(m.bySubdomain, tunnel.Subdomain)
		}
	}
}

func (m *Manager) createTunnel(agentID string, request protocol.CreateTunnelPayload) (Tunnel, error) {
	if request.Protocol != "http" {
		return Tunnel{}, invalidTunnel("only the http protocol is supported")
	}
	if request.Port < 1 || request.Port > 65535 {
		return Tunnel{}, invalidTunnel("port must be between 1 and 65535")
	}
	host := request.Host
	if host == "" {
		host = "localhost"
	}
	if !hostPattern.MatchString(host) {
		return Tunnel{}, invalidTunnel("host must be a hostname or an IP address")
	}
	var passwordHash []byte
	if request.Password != "" {
		if n := len([]rune(request.Password)); n < minPasswordLength || n > 128 {
			return Tunnel{}, invalidTunnel(fmt.Sprintf("password must have %d to 128 characters", minPasswordLength))
		}
		sum := sha256.Sum256([]byte(request.Password))
		passwordHash = sum[:]
	}
	subdomain := strings.ToLower(request.Subdomain)
	if subdomain != "" && !subdomainPattern.MatchString(subdomain) {
		return Tunnel{}, invalidTunnel("subdomain must use 1 to 63 lowercase letters, digits or inner hyphens")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.agents[agentID]; !ok {
		return Tunnel{}, invalidTunnel("agent is not registered")
	}
	if subdomain == "" {
		for subdomain == "" || m.bySubdomain[subdomain] != "" {
			subdomain = randomSubdomain()
		}
	} else if _, taken := m.bySubdomain[subdomain]; taken {
		return Tunnel{}, &tunnelError{protocol.CodeSubdomainTaken, fmt.Sprintf("subdomain %q is already in use", subdomain)}
	}
	tunnel := Tunnel{
		ID: "tun_" + uuid.NewString(), Subdomain: subdomain, AgentID: agentID, Protocol: request.Protocol, Host: host, Port: request.Port,
		CreatedAt: time.Now(), passwordHash: passwordHash, stats: &tunnelStats{},
	}
	m.tunnels[tunnel.ID] = tunnel
	m.bySubdomain[subdomain] = tunnel.ID
	return tunnel, nil
}

func (m *Manager) closeTunnel(agentID, tunnelID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	tunnel, ok := m.tunnels[tunnelID]
	if !ok || tunnel.AgentID != agentID {
		return &tunnelError{protocol.CodeUnknownTunnel, "this agent has no such tunnel"}
	}
	delete(m.tunnels, tunnelID)
	delete(m.bySubdomain, tunnel.Subdomain)
	return nil
}

// route returns the tunnel serving a subdomain and its agent's session.
func (m *Manager) route(subdomain string) (Tunnel, *yamux.Session, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.lookupLocked(m.bySubdomain[subdomain])
}

func (m *Manager) tunnel(id string) (Tunnel, *yamux.Session, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.lookupLocked(id)
}

func (m *Manager) lookupLocked(id string) (Tunnel, *yamux.Session, bool) {
	tunnel, ok := m.tunnels[id]
	if !ok {
		return Tunnel{}, nil, false
	}
	agent, ok := m.agents[tunnel.AgentID]
	if !ok {
		return Tunnel{}, nil, false
	}
	return tunnel, agent.session, true
}

// list returns every tunnel sorted by subdomain; url builds its public URL.
func (m *Manager) list(url func(subdomain string) string) []TunnelInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()
	list := make([]TunnelInfo, 0, len(m.tunnels))
	for _, tunnel := range m.tunnels {
		info := TunnelInfo{
			Subdomain: tunnel.Subdomain, URL: url(tunnel.Subdomain), Target: net.JoinHostPort(tunnel.Host, fmt.Sprint(tunnel.Port)),
			Protected: tunnel.Protected(), AgentID: tunnel.AgentID, CreatedAt: tunnel.CreatedAt, Requests: tunnel.stats.requests.Load(),
		}
		if last := tunnel.stats.lastRequest.Load(); last != 0 {
			at := time.Unix(0, last)
			info.LastRequest = &at
		}
		list = append(list, info)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Subdomain < list[j].Subdomain })
	return list
}

func (m *Manager) counts() (agents, tunnels int) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.agents), len(m.tunnels)
}

const subdomainAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

func randomSubdomain() string {
	b := make([]byte, 10)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = subdomainAlphabet[int(b[i])%len(subdomainAlphabet)]
	}
	return string(b)
}

var errTunnelGone = errors.New("tunnel is no longer connected")
