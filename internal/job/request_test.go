package job

import (
	"bytes"
	"testing"
)

func TestRequestIdentity(t *testing.T) {
	r := SubmitRequest{RequestID: "key", TaskID: "group", Root: "/projects/app", CWD: "./sub", Argv: []string{"./tool", "a", "b"}, Workload: "build"}
	digest, err := r.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	other := r
	other.CWD = "/projects/app/sub"
	other.Env = map[string]string{}
	got, err := other.Normalize()
	if err != nil || !bytes.Equal(got, digest) {
		t.Fatal("equivalent parameters mismatch")
	}
	for _, change := range []func(*SubmitRequest){
		func(s *SubmitRequest) { s.Argv = []string{"./tool", "b", "a"} },
		func(s *SubmitRequest) { s.TaskID = "other" },
		func(s *SubmitRequest) { s.Env = map[string]string{"FOO": "bar"} },
	} {
		other = r
		change(&other)
		got, err = other.Normalize()
		if err != nil || bytes.Equal(got, digest) {
			t.Fatal("changed parameters matched")
		}
	}
}
