package disk

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Threshold is either an absolute byte count or hundredths of a percent.
type Threshold struct {
	Bytes       int64
	BasisPoints int64
}

const hundredthGB int64 = 10_000_000

func (t Threshold) Valid() bool {
	if t.BasisPoints != 0 {
		return t.Bytes == 0 && t.BasisPoints > 0 && t.BasisPoints < 10000
	}
	return t.Bytes >= Reserve && t.Bytes%hundredthGB == 0
}

var thresholdPattern = regexp.MustCompile(`^([0-9]{1,10})(?:\.([0-9]{1,2}))? *(%|GB)$`)

func (t *Threshold) UnmarshalText(text []byte) error {
	parts := thresholdPattern.FindStringSubmatch(strings.ToUpper(strings.TrimSpace(string(text))))
	if parts == nil {
		return errors.New("disk-minimum: expected 5% or 10GB, up to two decimal places")
	}
	whole, _ := strconv.ParseInt(parts[1], 10, 64)
	fraction, _ := strconv.ParseInt((parts[2] + "00")[:2], 10, 64)
	units := whole*100 + fraction
	if parts[3] == "%" {
		if units < 1 || units >= 10000 {
			return errors.New("disk-minimum: expected 0.01% to 99.99%")
		}
		*t = Threshold{BasisPoints: units}
	} else {
		if units > ((1<<63)-1)/hundredthGB || units*hundredthGB < Reserve {
			return errors.New("disk-minimum: GB value out of range")
		}
		*t = Threshold{Bytes: units * hundredthGB}
	}
	return nil
}

func (t Threshold) String() string {
	units, suffix := t.BasisPoints, "%"
	if units == 0 {
		units, suffix = t.Bytes/hundredthGB, "GB"
	}
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%d.%02d", units/100, units%100), "0"), ".") + suffix
}

func (t Threshold) MarshalText() ([]byte, error) { return []byte(t.String()), nil }

func (t Threshold) minimum(total int64) int64 {
	if t.BasisPoints == 0 {
		return t.Bytes
	}
	// Round up without multiplying the entire volume by the percentage.
	const scale = 10000
	return max(Reserve, total/scale*t.BasisPoints+(total%scale*t.BasisPoints+scale-1)/scale)
}
