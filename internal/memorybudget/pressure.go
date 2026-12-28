package memorybudget

// Repeated reads of one sample do not advance a streak. A long gap breaks
// the evidence of sustained pressure or recovery but never releases a pause.
type latch struct {
	last, counted int64
	streak        int
	paused        bool
}

func (l *latch) gap() {
	l.counted, l.streak = 0, 0
}

func (l *latch) observe(at int64, level int32, restored bool) {
	if at <= l.last && level != 4 {
		return
	}
	if at-l.last > 2*FreshMS {
		l.gap()
	}
	l.last = at
	if level == 4 {
		l.paused = true
		l.gap()
		return
	}
	// Count warnings before a pause and healthy samples during a pause.
	if (!l.paused && level != 2) || (l.paused && (level != 1 || !restored)) {
		l.gap()
		return
	}
	if l.counted != 0 && at-l.counted < FreshMS {
		return
	}
	l.counted = at
	l.streak++
	if (!l.paused && l.streak == 2) || (l.paused && l.streak == 3) {
		l.paused = !l.paused
		l.gap()
	}
}
