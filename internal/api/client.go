package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"slices"
	"time"

	"resourcebroker/internal/config"
	"resourcebroker/internal/job"
	"resourcebroker/internal/leases"
)

type Client struct {
	net.Conn
	decoder *json.Decoder
	seq     int
	until   time.Time
}

// WaitJob batches bounded socket waits so a long build needs fewer agent turns.
// Each request still releases a disconnected client's waiter within eight seconds.
func (c *Client) WaitJob(p WaitParams) (json.RawMessage, error) {
	if p.ID == "" || p.AcquireID != "" || p.TimeoutMS < 1 || p.TimeoutMS > 45000 {
		return nil, failure(job.ErrInvalid)
	}
	until := time.Now().Add(time.Duration(p.TimeoutMS) * time.Millisecond)
	for {
		p.TimeoutMS = min(p.TimeoutMS, 8000)
		var raw json.RawMessage
		if err := c.Call("v1.wait", p, &raw); err != nil {
			return nil, err
		}
		var snapshot struct {
			Finished *int64 `json:"finished-at-ms"`
		}
		if err := json.Unmarshal(raw, &snapshot); err != nil {
			return nil, err
		}
		p.TimeoutMS = int(time.Until(until).Milliseconds())
		if snapshot.Finished != nil || p.TimeoutMS <= 0 {
			return raw, nil
		}
	}
}

func Connect(dir string) (*Client, error) {
	conn, err := net.DialTimeout("unix", socket(dir), time.Second)
	if err != nil {
		return nil, fmt.Errorf("broker_unavailable: %w", err)
	}
	c := &Client{Conn: conn, decoder: json.NewDecoder(conn)}
	deadline := time.Now().Add(3 * time.Second)
	for {
		var h struct {
			Version int
			Ready   bool
		}
		if err = c.Call("v1.hello", struct{}{}, &h); err != nil {
			conn.Close()
			return nil, err
		}
		if h.Version != 1 {
			conn.Close()
			return nil, fmt.Errorf("incompatible protocol version %d", h.Version)
		}
		if h.Ready {
			return c, nil
		}
		if time.Now().After(deadline) {
			conn.Close()
			return nil, recovering()
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Inspect asks once, with a single bounded reply budget for the handshake
// and the passive query. Older brokers may only have v1.service-status.
func Inspect(dir string) (DoctorResult, bool, error) {
	var state DoctorResult
	conn, err := net.DialTimeout("unix", socket(dir), time.Second)
	if err != nil {
		return state, false, err
	}
	defer conn.Close()
	c := &Client{Conn: conn, decoder: json.NewDecoder(io.LimitReader(conn, 64<<10)), until: time.Now().Add(2 * time.Second)}
	var h struct {
		Version int
		Ready   bool
		Methods []string
	}
	if err = c.Call("v1.hello", struct{}{}, &h); err != nil {
		return state, false, err
	}
	if h.Version != 1 {
		return state, false, fault(-32010, "incompatible_version", "unsupported protocol")
	}
	if !h.Ready {
		return state, false, recovering()
	}
	full := slices.Contains(h.Methods, "v1.doctor")
	method := "v1.service-status"
	if full {
		method = "v1.doctor"
	} else if !slices.Contains(h.Methods, method) {
		return state, false, nil
	}
	var reply struct {
		ServiceStatus
		Current   *bool
		Providers *leases.ProviderHealth
	}
	if err := c.Call(method, struct{}{}, &reply); err != nil {
		return state, false, err
	}
	if reply.PID <= 0 || reply.Schema <= 0 || reply.Version == "" || reply.Commit == "" {
		return state, false, fmt.Errorf("invalid service status")
	}
	if full {
		p := reply.Providers
		if reply.Current == nil || p == nil {
			return state, false, fmt.Errorf("incomplete diagnosis")
		}
		remaining := config.MaxProviders
		for _, n := range []int{p.Unknown, p.Offline, p.Empty, p.Unavailable, p.Online} {
			if n < 0 || n > remaining {
				return state, false, fmt.Errorf("invalid provider counts")
			}
			remaining -= n
		}
		state.Current, state.Providers = *reply.Current, *p
	}
	state.PID, state.Version, state.Commit, state.Schema = reply.PID, reply.Version, reply.Commit, reply.Schema
	return state, full, nil
}

func (c *Client) Call(method string, params, result any) error {
	c.seq++
	msg, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": c.seq, "method": method, "params": params})
	if err != nil {
		return err
	}
	if len(msg) > maxRequest {
		return fmt.Errorf("request exceeds %d bytes", maxRequest)
	}
	deadline := 10 * time.Second
	if method == "v1.confirm" {
		deadline = config.ConfirmTimeout
	} else if method == "v1.artifact" {
		deadline = 30 * time.Minute
	}
	if c.until.IsZero() {
		c.SetDeadline(time.Now().Add(deadline))
	} else {
		c.SetDeadline(c.until)
	}
	if _, err = c.Write(append(msg, '\n')); err != nil {
		return err
	}
	var response struct {
		JSONRPC string
		ID      int
		Result  json.RawMessage
		Error   *RPCError
	}
	if err = c.decoder.Decode(&response); err != nil {
		return err
	}
	if response.ID != c.seq || response.JSONRPC != "2.0" {
		return fmt.Errorf("invalid broker response")
	}
	if response.Error != nil {
		return response.Error
	}
	return json.Unmarshal(response.Result, result)
}
