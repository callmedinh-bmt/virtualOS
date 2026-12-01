package qemu

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"time"
)

const (
	dialTimeout       = 3 * time.Second
	defaultQMPTimeout = 10 * time.Second
)

// qmpClient is a minimal one-shot QMP client. The backend dials a fresh
// connection per operation, so there is no shared connection state to race on
// and a timed-out call can never poison later ones.
type qmpClient struct {
	conn net.Conn
	dec  *json.Decoder
	log  *slog.Logger
}

type qmpMessage struct {
	Return json.RawMessage `json:"return"`
	Error  *struct {
		Class string `json:"class"`
		Desc  string `json:"desc"`
	} `json:"error"`
	Event string          `json:"event"`
	QMP   json.RawMessage `json:"QMP"`
}

// dialQMP connects and completes the capabilities handshake.
func dialQMP(ctx context.Context, ep QMPEndpoint, log *slog.Logger) (*qmpClient, error) {
	d := net.Dialer{Timeout: dialTimeout}
	conn, err := d.DialContext(ctx, ep.Network, ep.Addr)
	if err != nil {
		return nil, fmt.Errorf("dial qmp %s %s: %w", ep.Network, ep.Addr, err)
	}
	c := &qmpClient{conn: conn, dec: json.NewDecoder(conn), log: log}
	if err := c.handshake(ctx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return c, nil
}

// Close closes the socket.
func (c *qmpClient) Close() error { return c.conn.Close() }

// arm ties the connection deadline to ctx so blocking reads honour cancellation.
func (c *qmpClient) arm(ctx context.Context) (func(), error) {
	dl, ok := ctx.Deadline()
	if !ok {
		dl = time.Now().Add(defaultQMPTimeout)
	}
	if err := c.conn.SetDeadline(dl); err != nil {
		return nil, fmt.Errorf("set qmp deadline: %w", err)
	}
	stop := context.AfterFunc(ctx, func() {
		if err := c.conn.SetDeadline(time.Now()); err != nil {
			c.log.Debug("qmp abort deadline failed", "err", err)
		}
	})
	return func() { stop() }, nil
}

func (c *qmpClient) handshake(ctx context.Context) error {
	disarm, err := c.arm(ctx)
	if err != nil {
		return err
	}
	defer disarm()
	var greeting qmpMessage
	if err := c.dec.Decode(&greeting); err != nil {
		return fmt.Errorf("read qmp greeting: %w", err)
	}
	if greeting.QMP == nil {
		return fmt.Errorf("unexpected qmp greeting")
	}
	_, err = c.roundTrip("qmp_capabilities", nil)
	return err
}

// Execute sends a command and returns its raw "return" value. Asynchronous
// events arriving meanwhile are logged and skipped.
func (c *qmpClient) Execute(ctx context.Context, cmd string, args map[string]any) (json.RawMessage, error) {
	disarm, err := c.arm(ctx)
	if err != nil {
		return nil, err
	}
	defer disarm()
	out, err := c.roundTrip(cmd, args)
	if err != nil && ctx.Err() != nil {
		return nil, fmt.Errorf("qmp %s: %w", cmd, ctx.Err())
	}
	return out, err
}

func (c *qmpClient) roundTrip(cmd string, args map[string]any) (json.RawMessage, error) {
	req := map[string]any{"execute": cmd}
	if args != nil {
		req["arguments"] = args
	}
	if err := json.NewEncoder(c.conn).Encode(req); err != nil {
		return nil, fmt.Errorf("send qmp %s: %w", cmd, err)
	}
	for {
		var m qmpMessage
		if err := c.dec.Decode(&m); err != nil {
			return nil, fmt.Errorf("read qmp reply to %s: %w", cmd, err)
		}
		switch {
		case m.Event != "":
			c.log.Debug("qmp event", "event", m.Event)
		case m.Error != nil:
			return nil, fmt.Errorf("qmp %s failed: %s: %s", cmd, m.Error.Class, m.Error.Desc)
		case m.Return != nil:
			return m.Return, nil
		}
	}
}

// HumanCommand runs an HMP command (savevm/loadvm/delvm). HMP reports errors as
// plain text in the return value, so non-empty output is returned for the caller to judge.
func (c *qmpClient) HumanCommand(ctx context.Context, line string) (string, error) {
	raw, err := c.Execute(ctx, "human-monitor-command", map[string]any{"command-line": line})
	if err != nil {
		return "", err
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", fmt.Errorf("decode hmp output: %w", err)
	}
	return s, nil
}

// QueryStatus returns QEMU's run state string (e.g. "running", "paused").
func (c *qmpClient) QueryStatus(ctx context.Context) (string, error) {
	raw, err := c.Execute(ctx, "query-status", nil)
	if err != nil {
		return "", err
	}
	var st struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return "", fmt.Errorf("decode query-status: %w", err)
	}
	return st.Status, nil
}
