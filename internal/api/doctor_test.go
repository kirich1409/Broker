package api

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"testing"
	"time"
)

func TestDoctorHandshake(t *testing.T) {
	const base = `"pid":1,"version":"dev","commit":"unknown","schema":8`
	const prefix = `{` + base + `,"current":true,"providers":`
	for _, tc := range []struct {
		method, name, result string
		valid                bool
	}{
		{"v1.service-status", "blank", "{}", false},
		{"v1.service-status", "legacy", "{" + base + "}", true},
		{"v1.doctor", "missing", "{" + base + "}", false},
		{"v1.doctor", "negative", prefix + `{"empty":-1}}`, false},
		{"v1.doctor", "sum", prefix + `{"offline":32,"unknown":1}}`, false},
		{"v1.doctor", "overflow", prefix + `{"online":9223372036854775807,"unavailable":2}}`, false},
		{"v1.doctor", "limit", prefix + `{"online":31,"unknown":1}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			method := tc.method
			dir, err := os.MkdirTemp("/tmp", "rbd-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			l, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket(dir), Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			l.SetDeadline(time.Now().Add(4 * time.Second))
			done := make(chan struct{})
			go func() {
				defer close(done)
				c, err := l.Accept()
				if err != nil {
					t.Error(err)
					return
				}
				defer c.Close()
				c.SetDeadline(time.Now().Add(4 * time.Second))
				dec := json.NewDecoder(c)
				for i, name := range []string{"v1.hello", method} {
					var req Request
					if err := dec.Decode(&req); err != nil || req.Method != name || string(req.Params) != "{}" {
						t.Error(err, req)
						return
					}
					result := fmt.Sprintf(`{"version":1,"ready":true,"methods":[%q]}`, method)
					if i == 1 {
						result = tc.result
					}
					fmt.Fprintf(c, "{\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":%s}\n", i+1, result)
				}
			}()
			d, full, err := Inspect(dir)
			<-done
			if (err == nil) != tc.valid || full != (tc.valid && method == "v1.doctor") || full && (!d.Current || d.Providers.Unknown != 1) {
				t.Fatal(d, full, err)
			}
		})
	}
}
