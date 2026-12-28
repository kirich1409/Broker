package job

// Only these bounded, public aggregates cross the API boundary. The private
// comparison key and provider identifiers are never part of a forecast.
type MemoryShadow struct {
	Blocked *MemoryForecast `json:"blocked,omitempty"`
	Launch  *MemoryForecast `json:"launch,omitempty"`
}

type MemoryForecast struct {
	Scope         string         `json:"scope"`
	Version       string         `json:"version"`
	At            int64          `json:"at-ms"`
	BlockedBy     string         `json:"blocked-by,omitempty"`
	Samples       *int           `json:"samples"`
	Peak          *int64         `json:"peak-bytes"`
	Growth        *int64         `json:"growth-bytes"`
	Decision      string         `json:"decision"`
	Reason        string         `json:"reason"`
	Host          MemorySnapshot `json:"host"`
	Outcome       string         `json:"outcome"`
	Observed      *int64         `json:"observed-bytes,omitempty"`
	Error         *int64         `json:"error-bytes,omitempty"`
	Underestimate *int64         `json:"underestimate-bytes,omitempty"`
}

type MemorySnapshot struct {
	At             int64  `json:"at-ms"`
	Free           *int64 `json:"free-bytes"`
	Reserve        int64  `json:"reserve-bytes"`
	Pressure       *int32 `json:"pressure-level"`
	InstanceGrowth *int64 `json:"instance-growth-bytes"`
	OtherJobs      int    `json:"other-jobs"`
}
