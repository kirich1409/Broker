// Package providers is the broker side of the external JSON-RPC driver
// protocol. One lazy, serial stdio session per driver isolates failures.
package providers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"time"
	"unicode/utf8"

	"resourcebroker/internal/config"
)

const Protocol = 1
const maxMessage = 256 << 10

var ErrInUse = errors.New("provider call in progress")
var ErrDriver = errors.New("provider unavailable")
var ErrUnsupported = errors.New("operation not supported by provider")

type Resource struct {
	Memory     *Memory             `json:"memory,omitempty"`
	Variants   [][]string          `json:"variants,omitempty"`
	Choices    map[string][]string `json:"choices,omitempty"`
	ID         string              `json:"id"`
	Type       string              `json:"type"`
	Instance   string              `json:"instance"`
	Tags       []string            `json:"tags"`
	State      string              `json:"state"`
	Generation string              `json:"generation,omitempty"`
	Connection map[string]string   `json:"connection,omitempty"`
}

// Memory is optional evidence, separate from the identity used for access.
// Both quantities refer only to the same set of processes on this Mac.
type Memory struct {
	Node      string `json:"node"`
	RunID     string `json:"run-id,omitempty"`
	At        int64  `json:"at-ms,omitempty"`
	Footprint *int64 `json:"local-footprint-bytes,omitempty"`
	Forecast  *int64 `json:"local-forecast-bytes,omitempty"`
	Stopped   bool   `json:"stopped,omitempty"`
	Synthetic bool   `json:"synthetic,omitempty"`
}

// Bad telemetry must not break discovery, preparation or cleanup.
func (m *Memory) UnmarshalJSON(data []byte) error {
	type fields Memory
	var v fields
	if json.Unmarshal(data, &v) == nil && len(v.Node) <= 128 && len(v.RunID) <= 128 &&
		(v.Footprint == nil || *v.Footprint >= 0) && (v.Forecast == nil || *v.Forecast >= 0) {
		*m = Memory(v)
	} else {
		*m = Memory{}
	}
	return nil
}

type Description struct {
	Protocol   int      `json:"protocol"`
	Types      []string `json:"types"`
	Operations []string `json:"operations"`
}

type Operation struct {
	Variant     []string `json:"variant,omitempty"`
	ID          string   `json:"id"`
	Generation  string   `json:"generation"`
	Instance    string   `json:"instance"`
	OperationID string   `json:"operation-id"`
}

type Client struct {
	config config.Provider
	dir    string
	// Access to process state is serialized and deadline-aware, even when
	// another call is waiting for a slow or wedged driver.
	gate     chan struct{}
	cmd      *exec.Cmd
	input    io.WriteCloser
	pipe     io.ReadCloser
	output   *bufio.Scanner
	lastUsed time.Time
	seq      uint64
	desc     Description
}

func New(dir, name string, cfg config.Provider) *Client {
	return &Client{dir: filepath.Join(dir, "providers", name), config: cfg, gate: make(chan struct{}, 1)}
}

func (c *Client) start() error {
	if err := os.MkdirAll(c.dir, 0700); err != nil {
		return err
	}
	cmd := exec.Command(c.config.Command, c.config.Args...)
	cmd.Env = append(cmd.Environ(), "BROKER_PROVIDER_DIR="+c.dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	input, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		input.Close()
		return err
	}
	// Never forward arbitrary provider logs (may include device credentials).
	cmd.Stderr = nil
	cmd.WaitDelay = time.Second
	if err = cmd.Start(); err != nil {
		input.Close()
		output.Close()
		return err
	}
	c.input = input
	c.pipe = output
	c.output = bufio.NewScanner(output)
	c.output.Buffer(make([]byte, 4096), maxMessage+1)
	c.cmd = cmd
	return nil
}

func (c *Client) Close() {
	c.gate <- struct{}{}
	defer func() { <-c.gate }()
	c.reset()
}

// Park only idle sessions. A recent operation or a concurrent call wins.
func (c *Client) Park(cutoff time.Time) {
	select {
	case c.gate <- struct{}{}:
	default:
		return
	}
	defer func() { <-c.gate }()
	if !c.lastUsed.After(cutoff) {
		c.reset()
	}
}

func (c *Client) reset() {
	if c.cmd == nil {
		return
	}
	c.input.Close()
	c.pipe.Close()
	// The direct child has not been reaped. Only its private group belongs to
	// this driver. Managed devices must outlive the stdio process.
	syscall.Kill(-c.cmd.Process.Pid, syscall.SIGKILL)
	c.cmd.Wait()
	c.cmd = nil
	c.desc = Description{}
}

func (c *Client) exchange(method string, params, result any) error {
	c.seq++
	msg, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": c.seq, "method": method, "params": params})
	if err != nil || len(msg) > maxMessage {
		return ErrDriver
	}
	if _, err = c.input.Write(append(msg, '\n')); err != nil || !c.output.Scan() {
		return ErrDriver
	}
	line := c.output.Bytes()
	var response struct {
		JSONRPC string
		ID      uint64
		Result  json.RawMessage
		Error   json.RawMessage
	}
	if !utf8.Valid(line) || json.Unmarshal(line, &response) != nil || response.ID != c.seq || response.JSONRPC != "2.0" || len(response.Error) != 0 || len(response.Result) == 0 || bytes.Equal(response.Result, []byte("null")) {
		return ErrDriver
	}
	if json.Unmarshal(response.Result, result) != nil {
		return ErrDriver
	}
	return nil
}

// Cancellation terminates the child and drains the worker before reusing the
// session. An ambiguous prepare is always reconciled by generation.
func (c *Client) call(ctx context.Context, method string, params, result any) error {
	select {
	case c.gate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-c.gate }()
	return c.exchangeLocked(ctx, method, params, result)
}

func (c *Client) exchangeLocked(ctx context.Context, method string, params, result any) error {
	defer func() { c.lastUsed = time.Now() }()
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.cmd == nil {
		if err := c.start(); err != nil {
			return ErrDriver
		}
	}
	done := make(chan error, 1)
	go func() {
		if c.desc.Protocol == 0 {
			var d Description
			if err := c.exchange("initialize", map[string]int{"protocol": Protocol}, &d); err != nil || d.Protocol != Protocol || len(d.Types) == 0 || !slices.Contains(d.Operations, "list") || !slices.Contains(d.Operations, "prepare") || !slices.Contains(d.Operations, "release") {
				done <- ErrDriver
				return
			}
			c.desc = d
		}
		if !slices.Contains(c.desc.Operations, method) {
			done <- ErrUnsupported
			return
		}
		done <- c.exchange(method, params, result)
	}()
	select {
	case err := <-done:
		if err != nil && err != ErrUnsupported {
			c.reset()
		}
		return err
	case <-ctx.Done():
		syscall.Kill(-c.cmd.Process.Pid, syscall.SIGKILL)
		c.input.Close()
		c.pipe.Close()
		<-done
		c.reset()
		return ctx.Err()
	}
}

func valid(r Resource) bool {
	if r.ID == "" || r.Type == "" || r.Instance == "" || len(r.ID) > 256 || len(r.Type) > 64 || len(r.Instance) > 256 || len(r.Tags) > 32 {
		return false
	}
	if len(r.Variants) > 128 || len(r.Variants) > 0 && r.State != "cold" {
		return false
	}
	if len(r.Choices) > 32 || len(r.Choices) > 0 && len(r.Variants) == 0 {
		return false
	}
	for key, options := range r.Choices {
		if key == "" || len(key) > 128 || len(options) == 0 || len(options) > 128 {
			return false
		}
		for _, tag := range options {
			if tag == "" || len(tag) > 128 {
				return false
			}
		}
	}
	for _, tags := range r.Variants {
		if len(r.Choices) > 0 && len(tags)+len(r.Tags) >= 32 {
			return false
		}
		if len(tags) == 0 || len(tags)+len(r.Tags) > 32 {
			return false
		}
		for _, tag := range tags {
			if tag == "" || len(tag) > 128 {
				return false
			}
		}
	}
	for _, tag := range r.Tags {
		if len(tag) > 128 {
			return false
		}
	}
	switch r.State {
	case "free", "cold":
		return r.Generation == ""
	case "unavailable":
		return true
	case "busy":
		return r.Generation != ""
	default:
		return false
	}
}

// Probe is for background discovery. A long preparation must not be
// mistaken for an unreachable provider when the stdio session is busy.
func (c *Client) Probe(ctx context.Context) ([]Resource, error) {
	select {
	case c.gate <- struct{}{}:
	default:
		return nil, ErrInUse
	}
	defer func() { <-c.gate }()
	return c.listLocked(ctx)
}

func (c *Client) List(ctx context.Context) ([]Resource, error) {
	select {
	case c.gate <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-c.gate }()
	return c.listLocked(ctx)
}

func (c *Client) listLocked(ctx context.Context) ([]Resource, error) {
	var out struct {
		Resources []Resource `json:"resources"`
	}
	if err := c.exchangeLocked(ctx, "list", struct{}{}, &out); err != nil {
		return nil, err
	}
	if out.Resources == nil || len(out.Resources) > 256 {
		return nil, ErrDriver
	}
	seen := map[string]bool{}
	for _, r := range out.Resources {
		if !valid(r) || seen[r.ID] || !slices.Contains(c.desc.Types, r.Type) {
			return nil, ErrDriver
		}
		seen[r.ID] = true
	}
	return out.Resources, nil
}
func (c *Client) Register(ctx context.Context, address string) (Resource, error) {
	var r Resource
	err := c.call(ctx, "register-existing", map[string]string{"address": address}, &r)
	if err == nil && !valid(r) {
		err = ErrDriver
	}
	return r, err
}

func (c *Client) Prepare(ctx context.Context, op Operation) (Resource, error) {
	var r Resource
	err := c.call(ctx, "prepare", op, &r)
	if err == nil && (!valid(r) || r.ID != op.ID || r.Generation != op.Generation || r.State != "busy" || len(r.Connection) == 0) {
		err = ErrDriver
	}
	return r, err
}

func (c *Client) Release(ctx context.Context, op Operation) (*Memory, error) {
	var reply struct {
		Memory     *Memory `json:"memory"`
		Clean      bool    `json:"clean"`
		Generation string  `json:"generation"`
	}
	if err := c.call(ctx, "release", op, &reply); err != nil {
		return nil, err
	}
	if !reply.Clean || reply.Generation != op.Generation {
		return nil, fmt.Errorf("%w: cleanup unconfirmed", ErrDriver)
	}
	return reply.Memory, nil
}

// VMRequest is optional owner administration, separate from lease discovery.
type VMRequest struct {
	Provider string   `json:"provider"`
	Action   string   `json:"action"`
	UUID     string   `json:"uuid,omitempty"`
	Mode     string   `json:"mode,omitempty"`
	Tags     []string `json:"tags,omitempty"`
	SSH      string   `json:"ssh,omitempty"`
}

type VM struct {
	UUID    string   `json:"uuid"`
	Name    string   `json:"name"`
	Backend string   `json:"backend"`
	Status  string   `json:"status"`
	Allowed bool     `json:"allowed"`
	Memory  int      `json:"memory-mib"`
	Tags    []string `json:"tags"`
}

func (c *Client) VM(ctx context.Context, req VMRequest) ([]VM, error) {
	var out []VM
	err := c.call(ctx, "vm", req, &out)
	if err == nil && out == nil {
		return nil, ErrDriver
	}
	return out, err
}
