package leases

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"resourcebroker/internal/config"
	"resourcebroker/internal/host"
	"resourcebroker/internal/providers"
)

func TestPressureGuardPrepareRetry(t *testing.T) {
	// Simulate a failed prepare followed by a list reporting the exact
	// same slot and instance, now requiring a cold launch.
	const driver = `import json, os, sys
from pathlib import Path
attempts=Path(os.environ["BROKER_PROVIDER_DIR"])/"attempts"
for line in sys.stdin:
    call=json.loads(line)
    response=dict(jsonrpc="2.0",id=call["id"])
    if call["method"]=="initialize":
        response["result"]=dict(protocol=1,types=["phone"],operations=["list","prepare","release"])
    elif call["method"]=="list":
        response["result"]=dict(resources=[dict(id="one",instance="first",type="phone",state="cold",tags=[])])
    else:
        with attempts.open("a") as out:
            out.write("x")
        response["error"]=dict(code=-32000,message="refused")
    print(json.dumps(response),flush=True)
`
	for _, tc := range []struct {
		name           string
		atConfirm, now bool
		want           string
	}{
		{"normal", false, false, "xx"}, {"paused", true, true, "x"}, {"resumed", true, false, "x"}, {"new_pause", false, true, "x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			client := providers.New(dir, "test", config.Provider{Command: "python3", Args: []string{"-c", driver}})
			defer client.Close()
			m := &Manager{drivers: map[string]*catalog{"test": {client: client}}}
			if tc.now {
				m.guard = &host.GuardView{State: "paused", Reason: "memory_pressure"}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			a := Assignment{Key: Key{Provider: "test", ID: "one"}, Instance: "first", Generation: "gen_test", Type: "phone"}
			if _, err := m.prepareOne(ctx, a, tc.atConfirm); err == nil {
				t.Fatal("unexpected success")
			}
			got, err := os.ReadFile(filepath.Join(dir, "providers", "test", "attempts"))
			if err != nil || string(got) != tc.want {
				t.Fatal(string(got), err)
			}
		})
	}
}
