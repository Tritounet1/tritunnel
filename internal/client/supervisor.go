package client

import (
	"context"
	"errors"
	"math/rand/v2"
	"sort"
	"sync"
	"time"

	"tritunnel/internal/protocol"
)

// TunnelStatus is a tunnel the supervisor keeps, online or waiting to return.
type TunnelStatus struct {
	Tunnel
	Online bool `json:"online"`
}

// Supervisor keeps a session to the gateway and the tunnels asked of it.
// When the connection drops it reconnects with backoff and recreates every
// tunnel under the same subdomain, so public URLs survive restarts.
type Supervisor struct {
	options Options
	logf    func(format string, args ...any)
	// MinBackoff and MaxBackoff bound the delay between reconnections.
	MinBackoff, MaxBackoff time.Duration

	mu      sync.Mutex
	session *Session
	wanted  map[string]*kept // by subdomain
	closed  bool
	stop    chan struct{}
}

type kept struct {
	spec   TunnelSpec
	tunnel Tunnel
	online bool
}

func NewSupervisor(options Options, logf func(format string, args ...any)) *Supervisor {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &Supervisor{options: options, logf: logf, MinBackoff: time.Second, MaxBackoff: 30 * time.Second, wanted: make(map[string]*kept), stop: make(chan struct{})}
}

// Expose creates a tunnel, connecting first if needed. Errors are returned
// as they are: an invalid request or a taken subdomain is not retried.
func (s *Supervisor) Expose(ctx context.Context, spec TunnelSpec) (Tunnel, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Tunnel{}, errors.New("tunnel supervisor is closed")
	}
	if existing, ok := s.wanted[spec.Subdomain]; ok && spec.Subdomain != "" {
		if existing.spec.target() == spec.target() {
			return existing.tunnel, nil
		}
		return Tunnel{}, &GatewayError{Code: protocol.CodeSubdomainTaken, Message: "this agent already uses subdomain " + spec.Subdomain + " for " + existing.spec.target()}
	}
	session, err := s.sessionLocked(ctx)
	if err != nil {
		return Tunnel{}, err
	}
	tunnel, err := session.Expose(ctx, spec)
	if err != nil {
		return Tunnel{}, err
	}
	spec.Subdomain = tunnel.Subdomain
	s.wanted[tunnel.Subdomain] = &kept{spec: spec, tunnel: tunnel, online: true}
	return tunnel, nil
}

// Close removes the tunnel for a subdomain.
func (s *Supervisor) Close(ctx context.Context, subdomain string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.wanted[subdomain]
	if !ok {
		return &GatewayError{Code: protocol.CodeUnknownTunnel, Message: "no tunnel uses subdomain " + subdomain}
	}
	delete(s.wanted, subdomain)
	if entry.online && s.session != nil {
		if err := s.session.CloseTunnel(ctx, entry.tunnel.ID); err != nil {
			var gatewayErr *GatewayError
			if !errors.As(err, &gatewayErr) {
				return err
			}
		}
	}
	return nil
}

// List returns the kept tunnels sorted by subdomain.
func (s *Supervisor) List() []TunnelStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := make([]TunnelStatus, 0, len(s.wanted))
	for _, entry := range s.wanted {
		list = append(list, TunnelStatus{Tunnel: entry.tunnel, Online: entry.online})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Subdomain < list[j].Subdomain })
	return list
}

// Shutdown closes the session and stops reconnecting.
func (s *Supervisor) Shutdown() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	close(s.stop)
	if s.session != nil {
		_ = s.session.Close()
		s.session = nil
	}
}

// sessionLocked returns the live session, dialing a new one if needed. A new
// session restores the kept tunnels before it is used.
func (s *Supervisor) sessionLocked(ctx context.Context) (*Session, error) {
	if s.session != nil {
		select {
		case <-s.session.Done():
			s.session = nil
		default:
			return s.session, nil
		}
	}
	session, err := Dial(ctx, s.options)
	if err != nil {
		return nil, err
	}
	// Tunnels of an earlier session died with it.
	for _, entry := range s.wanted {
		entry.online = false
	}
	s.session = session
	s.restoreLocked(ctx, session)
	go s.watch(session)
	return session, nil
}

func (s *Supervisor) restoreLocked(ctx context.Context, session *Session) {
	for _, entry := range s.wanted {
		if entry.online {
			continue
		}
		tunnel, err := session.Expose(ctx, entry.spec)
		if err != nil {
			// Usually the gateway has not yet noticed the old connection died.
			s.logf("tunnel %s not restored yet: %v", entry.spec.Subdomain, err)
			continue
		}
		entry.tunnel, entry.online = tunnel, true
		s.logf("tunnel restored: %s -> %s", tunnel.URL, tunnel.Target)
	}
}

// watch retries offline tunnels while the session lives, then reconnects.
func (s *Supervisor) watch(session *Session) {
	retry := time.NewTicker(5 * time.Second)
	defer retry.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-retry.C:
			s.mu.Lock()
			if s.session == session {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				s.restoreLocked(ctx, session)
				cancel()
			}
			s.mu.Unlock()
		case <-session.Done():
			s.reconnect(session)
			return
		}
	}
}

func (s *Supervisor) reconnect(lost *Session) {
	s.mu.Lock()
	if s.session != lost && s.session != nil {
		// An Expose call already replaced the lost session.
		s.mu.Unlock()
		return
	}
	s.session = nil
	for _, entry := range s.wanted {
		entry.online = false
	}
	if len(s.wanted) > 0 {
		s.logf("connection to the gateway lost, reconnecting")
	}
	s.mu.Unlock()
	delay := s.MinBackoff
	for {
		jitter := time.Duration(rand.Int64N(int64(delay)/5 + 1))
		select {
		case <-s.stop:
			return
		case <-time.After(delay + jitter):
		}
		s.mu.Lock()
		if s.closed || s.session != nil {
			// Shut down, or an Expose call already reconnected.
			s.mu.Unlock()
			return
		}
		if len(s.wanted) == 0 {
			// Nothing to keep: the next Expose call connects on demand.
			s.mu.Unlock()
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_, err := s.sessionLocked(ctx)
		cancel()
		s.mu.Unlock()
		if err == nil {
			return
		}
		s.logf("reconnect failed: %v (next attempt in %s)", err, min(delay*2, s.MaxBackoff))
		delay = min(delay*2, s.MaxBackoff)
	}
}
