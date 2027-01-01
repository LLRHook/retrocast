package gateway

import (
	"encoding/json"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

const (
	heartbeatInterval = 41250 * time.Millisecond
	heartbeatTimeout  = 10 * time.Second
	writeWait         = 10 * time.Second
	pongWait          = 60 * time.Second
	maxMessageSize    = 4096
	sendBufferSize    = 256
)

// connectionTiming is immutable once pumps start. Per-connection values let
// transport tests exercise production timing relationships without minute waits.
type connectionTiming struct {
	heartbeatInterval time.Duration
	heartbeatTimeout  time.Duration
	readWait          time.Duration
}

// replayRing is a fixed-capacity ring buffer of recent dispatch payloads.
// Evicted and cleared slots are zeroed so old payload slices can be reclaimed.
type replayRing struct {
	buf    []GatewayPayload
	seqs   []int64
	events []string
	head   int
	count  int
}

func (r *replayRing) push(seq int64, event string, raw json.RawMessage) (evictedSeq int64, evicted bool) {
	if r.buf == nil {
		r.buf = make([]GatewayPayload, replayBufferSize)
		r.seqs = make([]int64, replayBufferSize)
		r.events = make([]string, replayBufferSize)
	}
	var slot int
	if r.count < replayBufferSize {
		slot = (r.head + r.count) % replayBufferSize
		r.count++
	} else {
		slot = r.head
		evictedSeq = r.seqs[slot]
		evicted = true
		r.head = (r.head + 1) % replayBufferSize
	}
	r.seqs[slot] = seq
	r.events[slot] = event
	r.buf[slot] = GatewayPayload{
		Op:       OpDispatch,
		Data:     raw,
		Sequence: &r.seqs[slot],
		Event:    &r.events[slot],
	}
	return evictedSeq, evicted
}

func (r *replayRing) clear() {
	if r.count == 0 {
		return
	}
	for i := 0; i < r.count; i++ {
		slot := (r.head + i) % replayBufferSize
		r.buf[slot] = GatewayPayload{}
		r.seqs[slot] = 0
		r.events[slot] = ""
	}
	r.head = 0
	r.count = 0
}

func (r *replayRing) eachAfter(seq int64, fn func(GatewayPayload)) {
	for i := 0; i < r.count; i++ {
		p := r.buf[(r.head+i)%replayBufferSize]
		if p.Sequence != nil && *p.Sequence > seq {
			fn(p)
		}
	}
}

// Connection represents a single WebSocket client connection.
type Connection struct {
	UserID    int64
	SessionID string
	Conn      *websocket.Conn
	Send      chan []byte
	manager   *Manager
	sequence  atomic.Int64

	indexedUserID  int64
	replay         replayRing
	replayFloor    int64
	guildIDs       map[int64]bool
	expires        time.Time
	presenceStatus string
	closeOnce      sync.Once
	done           chan struct{}

	timing        connectionTiming
	lastHeartbeat atomic.Int64 // unix millis of last heartbeat ACK from client
}

func newConnection(conn *websocket.Conn, manager *Manager) *Connection {
	c := &Connection{
		Conn:    conn,
		Send:    make(chan []byte, sendBufferSize),
		manager: manager,
		timing:  connectionTiming{heartbeatInterval: heartbeatInterval, heartbeatTimeout: heartbeatTimeout, readWait: max(pongWait, heartbeatInterval+heartbeatTimeout)},
		done:    make(chan struct{}),
	}
	c.lastHeartbeat.Store(time.Now().UnixMilli())
	return c
}

// NextSequence increments and returns the next sequence number.
func (c *Connection) NextSequence() int64 {
	return c.sequence.Add(1)
}

// SendPayload marshals and queues a payload to be sent.
func (c *Connection) SendPayload(p GatewayPayload) {
	data, err := json.Marshal(p)
	if err != nil {
		slog.Error("marshal error", "userID", c.UserID, "error", err)
		return
	}
	c.sendBytes(data)
}

func (c *Connection) sendBytes(data []byte) {
	select {
	case c.Send <- data:
	default:
		c.Close() // Reconnect and replay rather than silently accepting a sequence gap.
	}
}

// SendEvent sends a dispatch event with a sequence number.
func (c *Connection) SendEvent(name string, data any) {
	prepared, err := prepareDispatch(name, data)
	if err != nil {
		return
	}
	c.manager.mu.Lock()
	defer c.manager.mu.Unlock()
	c.manager.sendPreparedLocked(c, &prepared)
}

// Close terminates the connection.
func (c *Connection) Close() {
	c.closeOnce.Do(func() {
		close(c.done)
		if c.Conn != nil {
			_ = c.Conn.Close()
		}
	})
}

// readPump reads messages from the WebSocket and handles them.
func (c *Connection) readPump() {
	defer func() {
		c.manager.unregister(c)
		c.Close()
	}()

	c.Conn.SetReadLimit(maxMessageSize)
	_ = c.Conn.SetReadDeadline(time.Now().Add(c.timing.readWait))
	c.Conn.SetPongHandler(func(string) error {
		_ = c.Conn.SetReadDeadline(time.Now().Add(c.timing.readWait))
		return nil
	})

	for {
		_, message, err := c.Conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseNormalClosure) {
				slog.Error("read error", "userID", c.UserID, "error", err)
			}
			return
		}
		_ = c.Conn.SetReadDeadline(time.Now().Add(c.timing.readWait))
		c.handleMessage(message)
	}
}

// writePump writes messages from the Send channel to the WebSocket,
// and sends heartbeats on a timer.
func (c *Connection) writePump() {
	heartbeatTicker := time.NewTicker(c.timing.heartbeatInterval)
	defer func() {
		heartbeatTicker.Stop()
		c.Close()
	}()

	for {
		select {
		case message, ok := <-c.Send:
			_ = c.Conn.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				_ = c.Conn.WriteMessage(websocket.CloseMessage, nil)
				return
			}
			if err := c.Conn.WriteMessage(websocket.TextMessage, message); err != nil {
				return
			}

		case <-heartbeatTicker.C:
			// Check if client responded to last heartbeat.
			lastAck := c.lastHeartbeat.Load()
			if time.Since(time.UnixMilli(lastAck)) > c.timing.heartbeatInterval+c.timing.heartbeatTimeout {
				slog.Warn("heartbeat timeout", "userID", c.UserID)
				return
			}

			_ = c.Conn.SetWriteDeadline(time.Now().Add(writeWait))
			c.SendPayload(GatewayPayload{Op: OpHeartbeat})

		case <-c.done:
			return
		}
	}
}

// handleMessage processes an incoming gateway payload from the client.
func (c *Connection) handleMessage(data []byte) {
	var payload GatewayPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		slog.Error("invalid payload", "userID", c.UserID, "error", err)
		return
	}

	switch payload.Op {
	case OpHeartbeat:
		c.lastHeartbeat.Store(time.Now().UnixMilli())
		c.manager.refreshPresence(c)
		c.SendPayload(GatewayPayload{Op: OpHeartbeatAck})

	case OpIdentify:
		if c.UserID != 0 {
			c.Close()
			return
		}
		c.manager.handleIdentify(c, payload.Data)

	case OpResume:
		if c.UserID != 0 {
			c.Close()
			return
		}
		c.manager.handleResume(c, payload.Data)

	case OpPresenceUpdate:
		c.manager.handlePresenceUpdate(c, payload.Data)
	}
}
