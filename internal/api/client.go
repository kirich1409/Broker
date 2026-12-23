package api

import (
	"encoding/json"
	"fmt"
	"net"
	"time"

	"resourcebroker/internal/config"
	"resourcebroker/internal/job"
)

type Client struct {
	net.Conn
	decoder *json.Decoder
	seq     int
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
	c.SetDeadline(time.Now().Add(deadline))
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
