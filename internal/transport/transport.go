// Package transport carries a yamux session over a WebSocket connection.
//
// The agent keeps one outbound WebSocket open. yamux multiplexes it into
// independent streams: the first stream opened by the agent carries JSON
// control messages, and the gateway opens one stream per visitor connection.
package transport

import (
	"io"
	"net"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
)

// MaxMessageSize bounds one WebSocket message. yamux writes at most one frame
// body per message, and a frame body never exceeds the stream window size.
const MaxMessageSize = 2 << 20

// Config returns the yamux settings shared by both ends. Keepalives detect a
// silent peer and keep idle connections open through reverse proxies.
func Config() *yamux.Config {
	config := yamux.DefaultConfig()
	config.KeepAliveInterval = 20 * time.Second
	config.ConnectionWriteTimeout = 15 * time.Second
	config.MaxStreamWindowSize = 1 << 20
	config.StreamOpenTimeout = 30 * time.Second
	config.LogOutput = io.Discard
	return config
}

// Conn adapts a WebSocket to net.Conn using binary messages as a byte stream.
type Conn struct {
	ws     *websocket.Conn
	reader io.Reader
	rmu    sync.Mutex
	wmu    sync.Mutex
}

func NewConn(ws *websocket.Conn) *Conn {
	ws.SetReadLimit(MaxMessageSize)
	return &Conn{ws: ws}
}

func (c *Conn) Read(p []byte) (int, error) {
	c.rmu.Lock()
	defer c.rmu.Unlock()
	for {
		if c.reader == nil {
			kind, reader, err := c.ws.NextReader()
			if err != nil {
				return 0, err
			}
			if kind != websocket.BinaryMessage {
				continue
			}
			c.reader = reader
		}
		n, err := c.reader.Read(p)
		if err == io.EOF {
			c.reader = nil
			if n > 0 {
				return n, nil
			}
			continue
		}
		return n, err
	}
}

func (c *Conn) Write(p []byte) (int, error) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if err := c.ws.WriteMessage(websocket.BinaryMessage, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *Conn) Close() error                       { return c.ws.Close() }
func (c *Conn) LocalAddr() net.Addr                { return c.ws.LocalAddr() }
func (c *Conn) RemoteAddr() net.Addr               { return c.ws.RemoteAddr() }
func (c *Conn) SetReadDeadline(t time.Time) error  { return c.ws.SetReadDeadline(t) }
func (c *Conn) SetWriteDeadline(t time.Time) error { return c.ws.SetWriteDeadline(t) }

func (c *Conn) SetDeadline(t time.Time) error {
	if err := c.ws.SetReadDeadline(t); err != nil {
		return err
	}
	return c.ws.SetWriteDeadline(t)
}
