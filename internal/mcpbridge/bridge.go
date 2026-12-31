// Package mcpbridge exposes only agent operations, with the same typed
// parameters, identifiers, errors and results as the local RPC API.
package mcpbridge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"resourcebroker/internal/api"
	"resourcebroker/internal/job"
	"resourcebroker/internal/leases"
	"resourcebroker/internal/version"
)

type bridge struct {
	dir    string
	server *mcp.Server
	calls  chan struct{}
}

func add[P any](b *bridge, name, description string) {
	mcp.AddTool(b.server, &mcp.Tool{Name: name, Description: description},
		func(ctx context.Context, _ *mcp.CallToolRequest, p P) (*mcp.CallToolResult, any, error) {
			select {
			case b.calls <- struct{}{}:
				defer func() { <-b.calls }()
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
			conn, err := api.Connect(b.dir)
			if err != nil {
				return toolError(err), nil, nil
			}
			defer conn.Close()
			// Closing this one connection cancels the caller's wait, never the job.
			stop := context.AfterFunc(ctx, func() { conn.Close() })
			defer stop()
			var raw json.RawMessage
			if w, ok := any(p).(api.WaitParams); ok && w.ID != "" {
				raw, err = conn.WaitJob(w)
			} else {
				err = conn.Call("v1."+name, p, &raw)
			}
			if err != nil {
				return toolError(err), nil, nil
			}
			return &mcp.CallToolResult{StructuredContent: raw, Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}}}, nil, nil
		})
}

func toolError(err error) *mcp.CallToolResult {
	var rpc *api.RPCError
	if !errors.As(err, &rpc) {
		rpc = &api.RPCError{Code: -32000, Message: "cannot reach broker", Data: api.ErrorData{Reason: "broker_unavailable", Retryable: true}}
	}
	data, _ := json.Marshal(rpc)
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: string(data)}}}
}

func Server(dir string, observeOnly bool) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "resource-broker", Version: version.Name},
		&mcp.ServerOptions{Capabilities: &mcp.ServerCapabilities{}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	b := &bridge{dir, server, make(chan struct{}, 6)}
	add[struct{}](b, "capabilities", "List configured workloads and resource availability. A cold Android Emulator slot can start a fresh headless AVD on confirm. Choose one variant. Local images carry local. For a specific hardware profile pick one model tag from choices keyed by a tag in that variant (e.g. choices.mobile). An on-demand variant may install a private SDK image only after confirm. A snapshot never reserves resources.")
	add[api.StatusParams](b, "status", "Read a job-id or acquire-id (pass exactly one). Queued commands include queue positions, reasons, holders and an optional wait estimate. Positions do not guarantee start order. For disk-wait, keep waiting on this ID. Do not delete files. Optional pressure-guard shows pauses and fallback to concurrency. Does not extend a lease.")
	add[api.WaitParams](b, "wait", "Wait on one job-id (timeout-ms 1..45000) or acquire-id (1..8000). Prefer 45000 for long builds when idle. On timeout a queued command includes the same queue snapshot as status. Neither cancels work nor extends a lease.")
	if observeOnly {
		return server
	}
	add[job.SubmitRequest](b, "submit", "Queue a heavy command with stable request-id, workload, absolute root, cwd and argv. Artifacts are required files relative to cwd. Timeout is a duration like 5m. Never auto-retry with a new key.")
	add[api.StatusParams](b, "cancel", "Explicitly cancel one job-id or pending acquire-id. A granted lease requires release.")
	add[api.LogParams](b, "logs", "Read stdout or stderr as base64 from offset, limit 1..65536 bytes.")
	add[api.ArtifactParams](b, "artifact", "Copy one published artifact by artifact-id into a new absolute destination file on this host.")
	add[leases.Request](b, "acquire", "Request all resource needs atomically. Each need requires all specified tags. For Android Emulator use emulator plus tags from one advertised variant, e.g. new, android-35, google_apis and optionally one model:pixel_7 from the matching choices group. Add local to avoid downloads. Use physical for a tagged phone. Omit tags to accept any matching resource. Check capabilities first. Use a stable request-id. Wait until offered, then confirm.")
	add[api.AcquireID](b, "confirm", "Accept a live offer and prepare all resources. If queued, wait on the same acquire-id until offered again, then confirm. Do not resubmit. Save the secret lease-id returned only once.")
	add[api.TokenParams](b, "access", "Read connection details for a valid lease-id. Does not extend TTL.")
	add[api.RenewParams](b, "renew", "Reset the sliding TTL. Reuse the same request-id when retrying the same renewal.")
	add[api.TokenParams](b, "release", "Save results first. Invalidate the lease-id and start cleanup. Temporary AVDs are deleted. Wait by acquire-id if necessary.")
	add[api.RegisterParams](b, "register-existing", "Register an existing managed resource through its configured provider.")
	return server
}

func Run(ctx context.Context, dir string, observeOnly bool) error {
	return Server(dir, observeOnly).Run(ctx, &mcp.StdioTransport{})
}
