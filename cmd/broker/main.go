package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"resourcebroker/internal/api"
	"resourcebroker/internal/executor"
	"resourcebroker/internal/job"
	"resourcebroker/internal/leases"
	"resourcebroker/internal/mcpbridge"
	"resourcebroker/internal/providers"
	"resourcebroker/internal/service"
	"resourcebroker/internal/version"
	"resourcebroker/internal/web"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "_exec" {
		os.Exit(executor.Gate(os.Args[2:]))
	}
	code, err := cli(os.Args[1:])
	if err != nil {
		var rpc *api.RPCError
		if errors.As(err, &rpc) {
			json.NewEncoder(os.Stderr).Encode(rpc)
		} else {
			fmt.Fprintln(os.Stderr, err)
		}
		os.Exit(125)
	}
	os.Exit(code)
}

func cli(args []string) (int, error) {
	if len(args) == 0 || args[0] == "--help" || args[0] == "help" {
		fmt.Print(usage)
		return 0, nil
	}
	if args[0] == "version" || args[0] == "--version" {
		if len(args) == 1 {
			fmt.Printf("broker %s (%s)\n", version.Name, version.Commit)
			return 0, nil
		}
		if len(args) == 2 && args[1] == "--json" {
			return 0, json.NewEncoder(os.Stdout).Encode(struct {
				Version string `json:"version"`
				Commit  string `json:"commit"`
			}{version.Name, version.Commit})
		}
		return 0, errors.New("usage: broker version [--json]")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return 0, err
	}
	name := args[0]
	args = args[1:]
	if name == "setup" {
		return 0, service.Setup(home, args, os.Stdout)
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	dir := fs.String("state-dir", filepath.Join(home, ".resource-broker"), "private state directory")
	var id string
	if name == "status" || name == "logs" || name == "wait" || name == "cancel" || name == "artifact" || name == "confirm" {
		if len(args) == 0 {
			return 0, fmt.Errorf("%s requires job-id", name)
		}
		id, args = args[0], args[1:]
	}
	var req job.SubmitRequest
	var detach, asJSON, observeOnly bool
	var destination, tokenFile string
	var acquisition leases.Request
	var need leases.Need
	var registration api.RegisterParams
	var vm providers.VMRequest
	var initProfile service.InitOptions
	if name == "access" || name == "renew" || name == "release" || name == "run" || name == "submit" {
		fs.StringVar(&req.LeaseID, "lease-id", "", "lease token (prefer --lease-file)")
		fs.StringVar(&tokenFile, "lease-file", "", "read token or confirm JSON from a private file, - for stdin")
	}
	var wait, idle time.Duration
	stream := "stdout"
	switch name {
	case "doctor":
		// flag normally echoes malformed options and defaults (including
		// the profile path). Keep even invocation failures shareable.
		fs.SetOutput(io.Discard)
		fs.BoolVar(&asJSON, "json", false, "structured diagnostic report")
	case "init":
		initProfile.Template = "minimal"
		if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
			initProfile.Template, args = args[0], args[1:]
		}
		fs.Usage = func() {
			fmt.Fprintln(fs.Output(), "broker init [minimal|gradle-android|xcode|node-playwright] [flags]\nPreview the full TOML on stdout. Stop the profile before applying.")
			fmt.Fprintln(fs.Output(), `After make install: "$HOME/.local/bin/broker" init xcode
Review the preview, then repeat with --apply and --replace SHA256 if shown.
Use the installed CLI to keep provider paths stable.`)
			fs.PrintDefaults()
		}
		fs.IntVar(&initProfile.Capacity, "capacity", 1, "compute slots (1..256)")
		fs.StringVar(&initProfile.Providers, "providers-dir", "", "provider scripts directory (default: CLI installation)")
		fs.StringVar(&initProfile.Serial, "serial", "", "dedicated Android ADB serial (private, included in TOML)")
		fs.BoolVar(&initProfile.Apply, "apply", false, "write the proposed file")
		fs.StringVar(&initProfile.Replace, "replace", "", "confirm complete replacement by current SHA-256")
	case "service":
		if len(args) == 0 {
			return 0, errors.New("usage: broker service start|status|stop|enable|disable [--state-dir DIR]")
		}
		id, args = args[0], args[1:]
		fs.BoolVar(&asJSON, "json", false, "structured output (default)")
	case "vm":
		if len(args) == 0 {
			return 0, errors.New("usage: broker vm list | allow UUID | deny UUID")
		}
		vm.Action, args = args[0], args[1:]
		fs.StringVar(&vm.Provider, "provider", "vm", "configured VM provider")
		switch vm.Action {
		case "allow", "deny":
			if len(args) == 0 || strings.HasPrefix(args[0], "-") {
				return 0, errors.New("expected VM UUID")
			}
			vm.UUID, args = args[0], args[1:]
			if vm.Action == "allow" {
				fs.StringVar(&vm.Mode, "mode", "persistent", "persistent or disposable")
				fs.StringVar(&vm.SSH, "ssh", "", "user@host:port for SSH instead of guest agent")
				fs.Func("tag", "OS or version tag, repeatable", func(s string) error { vm.Tags = append(vm.Tags, s); return nil })
			}
		case "list":
		default:
			return 0, errors.New("expected list, allow or deny")
		}
	case "web":
		fs.DurationVar(&idle, "idle-timeout", 15*time.Minute, "stop after the last viewer leaves")
	case "mcp":
		fs.BoolVar(&observeOnly, "observe-only", false, "expose only capabilities, status and wait")
	case "serve", "capabilities", "access", "release", "confirm":
	case "renew":
		fs.StringVar(&req.RequestID, "request-id", "", "stable retry key")
	case "register-existing":
		fs.StringVar(&registration.Provider, "provider", "", "provider name")
		fs.StringVar(&registration.Address, "address", "", "existing resource address")
	case "acquire":
		fs.StringVar(&acquisition.RequestID, "request-id", "", "stable retry key")
		fs.StringVar(&acquisition.TaskID, "task-id", "", "optional task group")
		fs.StringVar(&need.Type, "type", "", "resource type")
		fs.StringVar(&need.Provider, "provider", "", "specific provider, optional")
		fs.IntVar(&need.Count, "count", 1, "number required together")
		fs.Func("tag", "required tag, repeatable", func(value string) error { need.Tags = append(need.Tags, value); return nil })
		fs.Func("need", "JSON selector, repeat for composite leases", func(value string) error {
			var n leases.Need
			d := json.NewDecoder(strings.NewReader(value))
			d.DisallowUnknownFields()
			if err := d.Decode(&n); err != nil {
				return err
			}
			acquisition.Needs = append(acquisition.Needs, n)
			return nil
		})
	case "artifact":
		fs.StringVar(&destination, "out", "", "new local file path")
	case "wait":
		fs.DurationVar(&wait, "timeout", 5*time.Second, "maximum client wait (45s for jobs, 8s for acquisitions)")
		fallthrough
	case "status", "cancel":
		fs.BoolVar(&asJSON, "json", false, "structured output")
	case "logs":
		fs.StringVar(&stream, "stream", stream, "stdout or stderr")
	case "run", "submit":
		if len(args) == 0 || strings.HasPrefix(args[0], "-") {
			return 0, errors.New("usage: broker run build --root DIR --cwd DIR -- COMMAND [ARG...]")
		}
		req.Workload = args[0]
		args = args[1:]
		fs.StringVar(&req.Timeout, "timeout", "", "execution timeout (e.g. 5m)")
		fs.StringVar(&req.Temperature, "temperature", "", "known launch type (cold or hot)")
		fs.Func("artifact", "required output relative to cwd, repeatable", func(value string) error { req.Artifacts = append(req.Artifacts, value); return nil })
		fs.StringVar(&req.Root, "root", "", "workspace root")
		fs.StringVar(&req.CWD, "cwd", ".", "working directory relative to root")
		fs.StringVar(&req.TaskID, "task-id", "", "optional task group")
		fs.StringVar(&req.RequestID, "request-id", "", "stable retry key")
		fs.BoolVar(&detach, "detach", name == "submit", "return after submission")
		fs.BoolVar(&asJSON, "json", false, "structured output")
		fs.Func("env", "NAME=value for child", func(value string) error {
			key, v, ok := strings.Cut(value, "=")
			if !ok || key == "" {
				return errors.New("expected NAME=value")
			}
			if req.Env == nil {
				req.Env = make(map[string]string)
			}
			req.Env[key] = v
			return nil
		})
	default:
		return 0, fmt.Errorf("unknown command %q", name)
	}
	if err = fs.Parse(args); err != nil {
		if name == "doctor" {
			if errors.Is(err, flag.ErrHelp) {
				fmt.Println(doctorUsage)
				return 0, nil
			}
			return 0, errors.New(doctorUsage)
		}
		if errors.Is(err, flag.ErrHelp) {
			return 0, nil
		}
		return 0, err
	}
	if name != "run" && name != "submit" && fs.NArg() != 0 {
		return 0, errors.New("unexpected arguments")
	}
	if name == "init" || name == "doctor" {
		fs.Visit(func(f *flag.Flag) {
			if f.Value.String() == "" {
				err = fmt.Errorf("empty --%s", f.Name)
			}
		})
		if err != nil {
			return 0, err
		}
	}
	path, err := filepath.Abs(*dir)
	if err != nil {
		return 0, err
	}
	if name == "doctor" {
		report := service.Doctor(home, path)
		if asJSON {
			return report.ExitCode(), json.NewEncoder(os.Stdout).Encode(report)
		}
		_, err = fmt.Print(report.String())
		return report.ExitCode(), err
	}
	if name == "init" {
		return 0, service.Init(home, path, initProfile, os.Stdout, os.Stderr)
	}
	if name == "service" {
		status, err := service.Run(home, path, id)
		if err != nil {
			return 0, err
		}
		return 0, json.NewEncoder(os.Stdout).Encode(status)
	}
	if name == "mcp" {
		return 0, mcpbridge.Run(context.Background(), path, observeOnly)
	}
	if name == "web" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return 0, web.Run(ctx, path, idle, os.Stdout)
	}
	if name == "serve" {
		syscall.Umask(0077)
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return 0, api.Serve(ctx, path)
	}
	if tokenFile != "" {
		if req.LeaseID != "" {
			return 0, errors.New("use only one token source")
		}
		req.LeaseID, err = readToken(tokenFile)
		if err != nil {
			return 0, err
		}
	}
	client, err := api.Connect(path)
	if err != nil {
		return 0, err
	}
	defer client.Close()
	call := func(p any) (int, error) {
		var response json.RawMessage
		if err := client.Call("v1."+name, p, &response); err != nil {
			return 0, err
		}
		return 0, json.NewEncoder(os.Stdout).Encode(response)
	}
	switch name {
	case "capabilities":
		return call(struct{}{})
	case "vm":
		return call(vm)
	case "register-existing":
		return call(registration)
	case "acquire":
		if need.Type == "" && (len(need.Tags) > 0 || need.Provider != "") {
			return 0, job.ErrInvalid
		}
		if need.Type != "" {
			acquisition.Needs = append(acquisition.Needs, need)
		}
		if acquisition.RequestID == "" {
			acquisition.RequestID = job.ID("req")
		}
		fmt.Fprintln(os.Stderr, "request-id:", acquisition.RequestID)
		return call(acquisition)
	case "confirm":
		return call(api.AcquireID{ID: id})
	case "access", "release":
		return call(api.TokenParams{LeaseID: req.LeaseID})
	case "renew":
		if req.RequestID == "" {
			req.RequestID = job.ID("req")
		}
		fmt.Fprintln(os.Stderr, "request-id:", req.RequestID)
		return call(api.RenewParams{LeaseID: req.LeaseID, RequestID: req.RequestID})
	case "artifact":
		if destination == "" {
			return 0, errors.New("expected --out FILE")
		}
		dest, err := filepath.Abs(destination)
		if err != nil {
			return 0, err
		}
		var a job.Artifact
		if err = client.Call("v1.artifact", api.ArtifactParams{ID: id, Destination: dest}, &a); err != nil {
			return 0, err
		}
		return 0, json.NewEncoder(os.Stdout).Encode(a)
	case "status", "cancel", "wait":
		if strings.HasPrefix(id, "acq_") {
			if name == "wait" {
				return call(api.WaitParams{AcquireID: id, TimeoutMS: int(wait.Milliseconds())})
			}
			return call(api.StatusParams{AcquireID: id})
		}
		var j job.Job
		if name == "wait" {
			raw, err := client.WaitJob(api.WaitParams{ID: id, TimeoutMS: int(wait.Milliseconds())})
			if err != nil {
				return 0, err
			}
			if err := json.Unmarshal(raw, &j); err != nil {
				return 0, err
			}
		} else if err = client.Call("v1."+name, api.StatusParams{ID: id}, &j); err != nil {
			return 0, err
		}
		if asJSON {
			return 0, json.NewEncoder(os.Stdout).Encode(j)
		}
		fmt.Print(j.ID, " ", j.State)
		if j.Reason != nil {
			fmt.Print(" ", *j.Reason)
		}
		fmt.Println()
		if w := j.Disk; w != nil {
			available := "unknown"
			if w.Available != nil {
				available = fmt.Sprint(*w.Available)
			}
			fmt.Printf("disk-wait volume=%s available-bytes=%s", w.Volume, available)
			if w.Percent > 0 {
				fmt.Printf(" minimum-percent=%g", w.Percent)
			}
			if w.Minimum > 0 {
				fmt.Printf(" minimum-bytes=%d", w.Minimum)
			}
			fmt.Printf(" good-samples=%d/%d interval-ms=%d\n", w.Good, w.Required, w.IntervalMS)
		}
		if g := j.Guard; g != nil {
			fmt.Printf("pressure-guard state=%s degraded=%t", g.State, g.Degraded)
			if g.Reason != "" {
				fmt.Print(" reason=", g.Reason)
			}
			if g.Problem != "" {
				fmt.Print(" problem=", g.Problem)
			}
			fmt.Println()
		}
		if j.Queue != nil {
			printQueue(os.Stdout, j.Pool, j.Queue)
		}
		for _, a := range j.Artifacts {
			fmt.Println(a.ID, a.Name)
		}
		return 0, nil
	case "logs":
		var offset int64
		_, err = readLog(client, id, stream, &offset, os.Stdout)
		return 0, err
	}
	if req.Workload != "build" && req.Root == "" {
		req.Root = "."
	}
	if req.Root == "" || fs.NArg() == 0 {
		return 0, errors.New("expected --root DIR and command")
	}
	req.Root, err = filepath.Abs(req.Root)
	if err != nil {
		return 0, err
	}
	req.Argv = fs.Args()
	if req.RequestID == "" {
		req.RequestID = job.ID("req")
	}
	fmt.Fprintln(os.Stderr, "request-id:", req.RequestID)
	var receipt job.Receipt
	if err = client.Call("v1.submit", req, &receipt); err != nil {
		return 0, err
	}
	if detach {
		if asJSON {
			return 0, json.NewEncoder(os.Stdout).Encode(receipt)
		}
		fmt.Println(receipt.ID)
		return 0, nil
	}
	fmt.Fprintln(os.Stderr, "job-id:", receipt.ID)
	return follow(client, receipt.ID, asJSON)
}

func printQueue(out io.Writer, pool string, q *job.QueueInfo) {
	fmt.Fprintf(out, "queue position=%d pool=%q pool-position=%d used=%d capacity=%d elapsed-ms=%d reasons=%s\n",
		q.Position, pool, q.PoolPosition, q.Used, q.Capacity, q.ElapsedMS, strings.Join(q.Reasons, ","))
	if q.WorkspaceID != "" {
		fmt.Fprintf(out, "workspace-id=%s\n", q.WorkspaceID)
	}
	for _, h := range q.Holders {
		fmt.Fprintf(out, "holder job-id=%q task-id=%q pool=%q workspace-conflict=%t cleanup-pending=%t\n",
			h.ID, h.TaskID, h.Pool, h.Workspace, h.CleanupPending)
	}
	if e := q.Estimate; e != nil {
		if e.RemainingMS != nil {
			fmt.Fprintf(out, "estimated remaining-ms=%d samples=%d\n", *e.RemainingMS, e.Samples)
		} else {
			fmt.Fprintf(out, "estimate insufficient reason=%s samples=%d\n", e.Reason, e.Samples)
		}
	}
}

func readLog(c *api.Client, id, stream string, offset *int64, w io.Writer) (bool, error) {
	for {
		var chunk job.LogChunk
		params := api.LogParams{ID: id, Stream: stream, Offset: *offset, Limit: executor.MaxLogChunk}
		if err := c.Call("v1.logs", params, &chunk); err != nil {
			return false, err
		}
		if _, err := w.Write(chunk.Data); err != nil {
			return false, err
		}
		*offset = chunk.Next
		if chunk.EOF || len(chunk.Data) < params.Limit {
			return chunk.EOF, nil
		}
	}
}

func follow(c *api.Client, id string, asJSON bool) (int, error) {
	var stdout, stderr int64
	for {
		var j job.Job
		if err := c.Call("v1.status", api.StatusParams{ID: id}, &j); err != nil {
			return 0, err
		}
		if !asJSON {
			if _, err := readLog(c, id, "stdout", &stdout, os.Stdout); err != nil {
				return 0, err
			}
			if _, err := readLog(c, id, "stderr", &stderr, os.Stderr); err != nil {
				return 0, err
			}
		}
		if j.Finished != nil {
			if asJSON {
				if err := json.NewEncoder(os.Stdout).Encode(j); err != nil {
					return 0, err
				}
			} else {
				if j.StdoutTruncated || j.StderrTruncated {
					fmt.Fprintln(os.Stderr, "broker: output truncated")
				}
				if j.Reason != nil {
					fmt.Fprintln(os.Stderr, "broker:", *j.Reason)
				}
			}
			if !asJSON {
				for _, a := range j.Artifacts {
					fmt.Fprintln(os.Stderr, "artifact:", a.ID, a.Name)
				}
			}
			if j.State == job.TimedOut {
				return 124, nil
			}
			if j.State != job.Succeeded && j.ExitCode != nil && *j.ExitCode == 0 {
				return 125, nil
			}
			if j.Signal != nil {
				return 128 + *j.Signal, nil
			}
			if j.ExitCode != nil {
				return *j.ExitCode, nil
			}
			return 125, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func readToken(path string) (string, error) {
	var in io.Reader = os.Stdin
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return "", err
		}
		defer f.Close()
		in = f
	}
	b, err := io.ReadAll(io.LimitReader(in, 256<<10))
	if err != nil {
		return "", err
	}
	s := strings.TrimSpace(string(b))
	if strings.HasPrefix(s, "{") {
		var p api.TokenParams
		if json.Unmarshal(b, &p) != nil || p.LeaseID == "" {
			return "", errors.New("missing token in lease file")
		}
		return p.LeaseID, nil
	}
	if !strings.HasPrefix(s, "lease_") {
		return "", errors.New("invalid lease file")
	}
	return s, nil
}

const doctorUsage = "broker doctor [--state-dir DIR] [--json]"

const usage = `Resource Broker • local macOS coordinator

  broker version [--json]        broker --version
  broker doctor [--state-dir DIR] [--json]
  broker setup list              broker setup --help
  broker init [minimal|gradle-android|xcode|node-playwright] [--apply [--replace SHA256]]
  broker service start|status|stop|enable|disable [--state-dir DIR]
  broker serve [--state-dir DIR]
  broker mcp [--observe-only]     broker web [--idle-timeout 15m]
  broker capabilities
  broker vm list | allow UUID [--mode MODE] [--tag TAG] [--ssh USER@HOST:PORT] | deny UUID
  broker run CLASS --root DIR [--artifact FILE] [--timeout 10m] -- COMMAND ARG...
  broker submit CLASS --root DIR -- COMMAND ARG...
  broker status ID [--json]      broker wait ID [--timeout 5s]
  broker cancel ID               broker logs JOB-ID [--stream stderr]
  broker artifact ARTIFACT-ID --out FILE
  broker acquire --type TYPE [--tag TAG] [--count N]
  broker confirm ACQUIRE-ID      broker register-existing --provider NAME --address ADDR
  broker access|renew|release --lease-file FILE

All commands except version accept --state-dir DIR after the required ID or class.
Use --request-id KEY to retry an operation. Pass --help for command flags.
`
