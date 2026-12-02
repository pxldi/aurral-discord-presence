// Discord gateway client for a user account.
//
// Ported from navidrome/discord-rich-presence-plugin v2.0.0 (rpc.go), GPL-3.0.
// The plugin heartbeats on a fixed 41 s schedule; this reads the interval from
// HELLO, answers heartbeat requests, and drops the session on a missing ack,
// RECONNECT or INVALID_SESSION so the next update opens a fresh one.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const gatewayURL = "wss://gateway.discord.gg/?v=10&encoding=json"

// Gateway opcodes.
const (
	opDispatch       = 0
	opHeartbeat      = 1
	opIdentify       = 2
	opPresenceUpdate = 3
	opReconnect      = 7
	opInvalidSession = 9
	opHello          = 10
	opHeartbeatAck   = 11
)

// status_display_type: which field the member list shows. 1 is state, the
// artist, which is what Spotify shows there.
const statusDisplayState = 1

// Discord field limits.
const (
	maxTextLength = 128
	maxURLLength  = 256
)

// errAuthFailed is returned once Discord closed the session with 4004.
var errAuthFailed = errors.New("discord rejected the token (close 4004)")

type activity struct {
	Name              string             `json:"name"`
	Type              int                `json:"type"`
	Details           string             `json:"details"`
	State             string             `json:"state"`
	Application       string             `json:"application_id"`
	StatusDisplayType int                `json:"status_display_type"`
	Timestamps        activityTimestamps `json:"timestamps"`
	Assets            activityAssets     `json:"assets"`
	// Buttons are labels only; their URLs go in Metadata. Discord documents
	// them for RPC apps; whether a user account's gateway presence shows them
	// is what the BUTTON_* settings are there to find out.
	Buttons  []string          `json:"buttons,omitempty"`
	Metadata *activityMetadata `json:"metadata,omitempty"`
}

type activityMetadata struct {
	ButtonURLs []string `json:"button_urls"`
}

type activityTimestamps struct {
	Start int64 `json:"start"`
	End   int64 `json:"end,omitempty"`
}

type activityAssets struct {
	LargeImage string `json:"large_image,omitempty"`
	LargeText  string `json:"large_text,omitempty"`
	SmallImage string `json:"small_image,omitempty"`
	SmallText  string `json:"small_text,omitempty"`
}

type presencePayload struct {
	Activities []activity `json:"activities"`
	Since      int64      `json:"since"`
	Status     string     `json:"status"`
	Afk        bool       `json:"afk"`
}

type identifyPayload struct {
	Token      string             `json:"token"`
	Intents    int                `json:"intents"`
	Properties identifyProperties `json:"properties"`
}

type identifyProperties struct {
	OS      string `json:"os"`
	Browser string `json:"browser"`
	Device  string `json:"device"`
}

type gatewayMessage struct {
	Op int             `json:"op"`
	D  json.RawMessage `json:"d"`
	S  *int64          `json:"s"`
	T  string          `json:"t"`
}

func truncateText(s string) string {
	r := []rune(s)
	if len(r) <= maxTextLength {
		return s
	}
	return string(r[:maxTextLength-1]) + "…"
}

// session is one gateway connection.
type session struct {
	conn   *websocket.Conn
	cancel context.CancelFunc
	done   chan struct{} // closed when the read loop ends

	mu      sync.Mutex
	seq     *int64
	acked   bool
	closeEr error
}

func (s *session) alive() bool {
	select {
	case <-s.done:
		return false
	default:
		return true
	}
}

func (s *session) err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeEr
}

func (s *session) send(ctx context.Context, op int, d any) error {
	b, err := json.Marshal(map[string]any{"op": op, "d": d})
	if err != nil {
		return err
	}
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return s.conn.Write(wctx, websocket.MessageText, b)
}

func (s *session) heartbeat(ctx context.Context) error {
	s.mu.Lock()
	seq := s.seq
	s.acked = false
	s.mu.Unlock()
	return s.send(ctx, opHeartbeat, seq)
}

// discordClient keeps at most one session and opens it on demand.
type discordClient struct {
	token    string
	clientID string
	status   string
	log      *slog.Logger

	sess       *session
	authFailed bool
}

// connected reports whether a live session exists.
func (c *discordClient) connected() bool {
	return c.sess != nil && c.sess.alive()
}

// ensure opens a session if none is alive. It returns true when it opened a
// new one, since the presence then has to be sent again.
func (c *discordClient) ensure(ctx context.Context) (bool, error) {
	if c.authFailed {
		return false, errAuthFailed
	}
	if c.connected() {
		return false, nil
	}
	if c.sess != nil {
		if err := c.sess.err(); errors.Is(err, errAuthFailed) {
			c.authFailed = true
			return false, err
		}
		c.sess = nil
	}
	s, err := c.open(ctx)
	if err != nil {
		if errors.Is(err, errAuthFailed) {
			c.authFailed = true
		}
		return false, err
	}
	c.sess = s
	return true, nil
}

func (c *discordClient) open(parent context.Context) (*session, error) {
	c.log.Info("opening Discord gateway session")
	dctx, dcancel := context.WithTimeout(parent, 20*time.Second)
	defer dcancel()
	conn, _, err := websocket.Dial(dctx, gatewayURL, nil)
	if err != nil {
		return nil, fmt.Errorf("dial gateway: %w", err)
	}
	// READY for a user account carries the whole guild and friend list and
	// can run to several megabytes.
	conn.SetReadLimit(64 << 20)

	_, data, err := conn.Read(dctx)
	if err != nil {
		conn.CloseNow()
		return nil, fmt.Errorf("read HELLO: %w", err)
	}
	var hello gatewayMessage
	if err := json.Unmarshal(data, &hello); err != nil || hello.Op != opHello {
		conn.CloseNow()
		return nil, fmt.Errorf("expected HELLO, got op %d", hello.Op)
	}
	var hd struct {
		HeartbeatInterval int64 `json:"heartbeat_interval"`
	}
	_ = json.Unmarshal(hello.D, &hd)
	interval := time.Duration(hd.HeartbeatInterval) * time.Millisecond
	if interval <= 0 {
		interval = 41250 * time.Millisecond
	}

	ctx, cancel := context.WithCancel(context.Background())
	s := &session{conn: conn, cancel: cancel, done: make(chan struct{}), acked: true}
	ready := make(chan struct{})
	go c.readLoop(ctx, s, ready)
	go c.heartbeatLoop(ctx, s, interval)

	// The identify payload carries the token; it is never logged.
	if err := s.send(dctx, opIdentify, identifyPayload{
		Token:   c.token,
		Intents: 0,
		Properties: identifyProperties{
			OS:      "Windows 10",
			Browser: "Discord Client",
			Device:  "Discord Client",
		},
	}); err != nil {
		c.closeSession(s, websocket.StatusNormalClosure)
		return nil, fmt.Errorf("send IDENTIFY: %w", err)
	}

	select {
	case <-ready:
		c.log.Info("Discord session ready", "heartbeat", interval)
		return s, nil
	case <-s.done:
		if err := s.err(); err != nil {
			return nil, err
		}
		return nil, errors.New("gateway closed before READY")
	case <-dctx.Done():
		c.closeSession(s, websocket.StatusNormalClosure)
		return nil, errors.New("timed out waiting for READY")
	}
}

func (c *discordClient) readLoop(ctx context.Context, s *session, ready chan struct{}) {
	defer close(s.done)
	defer s.cancel()
	readySent := false
	for {
		_, data, err := s.conn.Read(ctx)
		if err != nil {
			s.mu.Lock()
			switch websocket.CloseStatus(err) {
			case 4004:
				s.closeEr = errAuthFailed
			case -1:
				s.closeEr = fmt.Errorf("gateway read: %w", err)
			default:
				s.closeEr = fmt.Errorf("gateway closed: %w", err)
			}
			s.mu.Unlock()
			if ctx.Err() == nil {
				c.log.Warn("Discord session ended", "err", s.err())
			}
			return
		}
		var m gatewayMessage
		if err := json.Unmarshal(data, &m); err != nil {
			continue
		}
		if m.S != nil {
			s.mu.Lock()
			s.seq = m.S
			s.mu.Unlock()
		}
		switch m.Op {
		case opDispatch:
			if m.T == "READY" && !readySent {
				readySent = true
				close(ready)
			}
		case opHeartbeat:
			_ = s.heartbeat(ctx)
		case opHeartbeatAck:
			s.mu.Lock()
			s.acked = true
			s.mu.Unlock()
		case opReconnect:
			c.log.Info("Discord asked for a reconnect")
			c.closeSession(s, websocket.StatusCode(4000))
		case opInvalidSession:
			c.log.Warn("Discord invalidated the session")
			c.closeSession(s, websocket.StatusNormalClosure)
		}
	}
}

func (c *discordClient) heartbeatLoop(ctx context.Context, s *session, interval time.Duration) {
	// First beat after interval*jitter, as the gateway docs ask.
	t := time.NewTimer(time.Duration(rand.Float64() * float64(interval)))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.mu.Lock()
		acked := s.acked
		s.mu.Unlock()
		if !acked {
			c.log.Warn("no heartbeat ack from Discord, dropping the session")
			c.closeSession(s, websocket.StatusCode(4000))
			return
		}
		if err := s.heartbeat(ctx); err != nil {
			c.closeSession(s, websocket.StatusCode(4000))
			return
		}
		t.Reset(interval)
	}
}

func (c *discordClient) closeSession(s *session, code websocket.StatusCode) {
	go func() {
		_ = s.conn.Close(code, "")
		s.cancel()
	}()
}

// SetActivity sends a presence with one activity.
func (c *discordClient) SetActivity(ctx context.Context, a activity) error {
	if !c.connected() {
		return errors.New("no Discord session")
	}
	a.Name = truncateText(a.Name)
	a.Details = truncateText(a.Details)
	a.State = truncateText(a.State)
	a.Assets.LargeText = truncateText(a.Assets.LargeText)
	return c.sess.send(ctx, opPresenceUpdate, presencePayload{
		Activities: []activity{a},
		Status:     c.status,
	})
}

// Clear removes the activity and closes the session, as the plugin did on
// stop. A closed session also drops the presence on Discord's side.
func (c *discordClient) Clear(ctx context.Context) {
	if !c.connected() {
		c.sess = nil
		return
	}
	s := c.sess
	c.sess = nil
	if err := s.send(ctx, opPresenceUpdate, presencePayload{Activities: []activity{}, Status: c.status}); err != nil {
		c.log.Warn("clearing activity failed", "err", err)
	}
	_ = s.conn.Close(websocket.StatusNormalClosure, "")
	s.cancel()
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
	}
}
