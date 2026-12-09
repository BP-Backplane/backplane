package protocol

import (
	"io"
	"net"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
)

// DefaultYamuxConfig returns shared Yamux multiplexer settings for Master and Agent.
func DefaultYamuxConfig() *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.KeepAliveInterval = 15 * time.Second
	cfg.MaxStreamWindowSize = 2 * 1024 * 1024
	cfg.LogOutput = io.Discard
	return cfg
}

// WSNetConn adapts a *websocket.Conn into a net.Conn suitable for yamux multiplexing.
type WSNetConn struct {
	ws      *websocket.Conn
	readMu  sync.Mutex
	writeMu sync.Mutex
	reader  io.Reader
}

// NewWSNetConn wraps an established WebSocket connection as a net.Conn.
func NewWSNetConn(ws *websocket.Conn) *WSNetConn {
	return &WSNetConn{ws: ws}
}

// Read reads stream bytes across sequential WebSocket binary frames.
func (c *WSNetConn) Read(p []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()

	for {
		if c.reader == nil {
			_, r, err := c.ws.NextReader()
			if err != nil {
				return 0, err
			}
			c.reader = r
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

// Write sends p as a single WebSocket binary message.
func (c *WSNetConn) Write(p []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	if err := c.ws.WriteMessage(websocket.BinaryMessage, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Close closes the underlying WebSocket connection.
func (c *WSNetConn) Close() error {
	return c.ws.Close()
}

// LocalAddr returns the local network address.
func (c *WSNetConn) LocalAddr() net.Addr {
	return c.ws.LocalAddr()
}

// RemoteAddr returns the remote network address.
func (c *WSNetConn) RemoteAddr() net.Addr {
	return c.ws.RemoteAddr()
}

// SetDeadline applies both read and write deadlines.
func (c *WSNetConn) SetDeadline(t time.Time) error {
	if err := c.ws.SetReadDeadline(t); err != nil {
		return err
	}
	return c.ws.SetWriteDeadline(t)
}

// SetReadDeadline sets the WebSocket read deadline.
func (c *WSNetConn) SetReadDeadline(t time.Time) error {
	return c.ws.SetReadDeadline(t)
}

// SetWriteDeadline sets the WebSocket write deadline.
func (c *WSNetConn) SetWriteDeadline(t time.Time) error {
	return c.ws.SetWriteDeadline(t)
}
