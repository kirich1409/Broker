package api

import (
	"resourcebroker/internal/disk"
	"testing"
)

func TestQueueReserve(t *testing.T) {
	e := failure(&disk.QueueReserveError{Available: 0})
	d := e.Data
	if e.Code != -32013 || d.Reason != "disk_reserve" || !d.Retryable || d.RetryAfterMS != 5000 || d.Volume != "state" || d.Available == nil || *d.Available != 0 || d.Minimum != disk.Reserve {
		t.Fatal(e, d)
	}
}
