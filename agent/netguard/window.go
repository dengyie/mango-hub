package netguard

import (
	"log"
	"strings"
	"sync"
	"time"
)

const (
	windowSlotsCount       = 1440 // 24h * 60m
	maxResetAwareDeltaB    = uint64(64) << 30
	maxSampleRateBytesPerS = uint64(2) << 30 // 2 GiB/s single-sample glitch guard
)

type minuteBucket struct {
	minuteEpoch int64
	upBytes     uint64
	downBytes   uint64
	samples     int
}

// WindowSnapshot captures rolling byte sums and latest counters for failsafe evaluation.
type WindowSnapshot struct {
	Initialized bool
	TotalUp     uint64
	TotalDown   uint64
	UpRate      uint64
	DownRate    uint64
	Up10m       uint64
	Down10m     uint64
	Up1h        uint64
	Down1h      uint64
	Up24h       uint64
	Down24h     uint64
}

// TrafficWindow maintains an in-memory 24-hour 1-minute ring buffer for local failsafe evaluation.
type TrafficWindow struct {
	mu          sync.RWMutex
	initialized bool
	lastAt      time.Time
	lastTotalUp uint64
	lastTotalDn uint64
	lastUpRate  uint64
	lastDnRate  uint64
	slots       [windowSlotsCount]minuteBucket
}

// Observe ingests cumulative network counters and current interface speeds.
func (w *TrafficWindow) Observe(now time.Time, totalUp, totalDown, upSpeed, downSpeed uint64) {
	now = now.UTC()
	w.mu.Lock()
	defer w.mu.Unlock()

	if !w.initialized {
		w.initialized = true
		w.lastAt = now
		w.lastTotalUp = totalUp
		w.lastTotalDn = totalDown
		w.lastUpRate = upSpeed
		w.lastDnRate = downSpeed
		return
	}

	dt := now.Sub(w.lastAt).Seconds()
	prevUp := w.lastTotalUp
	prevDn := w.lastTotalDn

	w.lastTotalUp = totalUp
	w.lastTotalDn = totalDown
	w.lastUpRate = upSpeed
	w.lastDnRate = downSpeed

	if dt < 0 {
		w.lastAt = now
		return
	}
	w.lastAt = now

	upDelta := safeResetAwareDelta(totalUp, prevUp)
	dnDelta := safeResetAwareDelta(totalDown, prevDn)

	// Reject physically impossible single-sample jumps (> 2 GiB/s * elapsed) as counter glitches.
	maxAllow := maxSampleRateBytesPerS * 5
	if dt > 1 {
		maxAllow = uint64(dt * float64(maxSampleRateBytesPerS))
	}
	if upDelta > maxAllow {
		log.Printf("[netguard] ignoring anomalous upload counter jump: delta=%d dt=%.2fs", upDelta, dt)
		upDelta = 0
	}
	if dnDelta > maxAllow {
		log.Printf("[netguard] ignoring anomalous download counter jump: delta=%d dt=%.2fs", dnDelta, dt)
		dnDelta = 0
	}

	minEpoch := now.Unix() / 60
	idx := int(((minEpoch % windowSlotsCount) + windowSlotsCount) % windowSlotsCount)
	slot := &w.slots[idx]
	if slot.minuteEpoch != minEpoch {
		*slot = minuteBucket{minuteEpoch: minEpoch}
	}
	slot.upBytes += upDelta
	slot.downBytes += dnDelta
	slot.samples++
}

// Snapshot returns rolling sums over 10m, 1h, and 24h ending at now.
func (w *TrafficWindow) Snapshot(now time.Time) WindowSnapshot {
	now = now.UTC()
	curMin := now.Unix() / 60

	w.mu.RLock()
	defer w.mu.RUnlock()

	snap := WindowSnapshot{
		Initialized: w.initialized,
		TotalUp:     w.lastTotalUp,
		TotalDown:   w.lastTotalDn,
		UpRate:      w.lastUpRate,
		DownRate:    w.lastDnRate,
	}
	for i := range w.slots {
		slot := w.slots[i]
		if slot.minuteEpoch <= 0 {
			continue
		}
		ageMin := curMin - slot.minuteEpoch
		if ageMin < 0 || ageMin >= windowSlotsCount {
			continue
		}
		snap.Up24h += slot.upBytes
		snap.Down24h += slot.downBytes
		if ageMin < 60 {
			snap.Up1h += slot.upBytes
			snap.Down1h += slot.downBytes
		}
		if ageMin < 10 {
			snap.Up10m += slot.upBytes
			snap.Down10m += slot.downBytes
		}
	}
	return snap
}

// SustainedExceeds returns true when the configured direction's rolling average rate over the
// last `minutes` distinct minutes meets/exceeds `rateBps` AND at least `minutes` buckets
// recorded active traffic at >= 25% of `rateBps` (preventing a 1-second burst from spoofing sustained traffic).
// When the current minute bucket is less than 20s old, we also check the immediately completed
// `minutes` full buckets ([1..minutes]) so cron/tick alignment near :00 never creates a blind spot.
func (w *TrafficWindow) SustainedExceeds(now time.Time, direction string, rateBps uint64, minutes int) (bool, uint64) {
	if rateBps == 0 || minutes <= 0 {
		return false, 0
	}
	if minutes > windowSlotsCount-1 {
		minutes = windowSlotsCount - 1
	}
	now = now.UTC()
	curMin := now.Unix() / 60
	secIntoMin := now.Unix() % 60
	minActiveBytesPerBucket := (rateBps * 60) / 4

	w.mu.RLock()
	defer w.mu.RUnlock()

	evalWindow := func(minAge, maxAge int64) (bool, uint64) {
		var totalBytes uint64
		activeBuckets := 0
		for i := range w.slots {
			slot := w.slots[i]
			if slot.minuteEpoch <= 0 {
				continue
			}
			ageMin := curMin - slot.minuteEpoch
			if ageMin < minAge || ageMin > maxAge {
				continue
			}
			v := metricByDirection(direction, slot.upBytes, slot.downBytes)
			totalBytes += v
			if v >= minActiveBytesPerBucket {
				activeBuckets++
			}
		}
		avgRate := totalBytes / uint64(minutes*60)
		if activeBuckets < minutes {
			return false, avgRate
		}
		return avgRate >= rateBps, avgRate
	}

	ok, avgRate := evalWindow(0, int64(minutes-1))
	if ok || secIntoMin >= 20 {
		return ok, avgRate
	}
	if okPrev, prevRate := evalWindow(1, int64(minutes)); okPrev {
		return true, prevRate
	} else if prevRate > avgRate {
		return false, prevRate
	}
	return false, avgRate
}

func safeResetAwareDelta(cur, prev uint64) uint64 {
	if cur >= prev {
		return cur - prev
	}
	if cur <= maxResetAwareDeltaB {
		return cur
	}
	return 0
}

func metricByDirection(direction string, up, down uint64) uint64 {
	switch strings.ToLower(strings.TrimSpace(direction)) {
	case "up":
		return up
	case "down":
		return down
	case "sum":
		return up + down
	case "min":
		if up < down {
			return up
		}
		return down
	case "max":
		fallthrough
	default:
		if up > down {
			return up
		}
		return down
	}
}
