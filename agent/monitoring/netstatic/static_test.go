package netstatic

import (
	"os"
	"path/filepath"
	"testing"

	gnet "github.com/shirou/gopsutil/v4/net"
)

func TestDeltaFlushThresholdPersistsToDisk(t *testing.T) {
	origPath := SaveFilePath
	origThreshold := DefaultFlushDeltaBytes
	t.Cleanup(func() {
		SaveFilePath = origPath
		DefaultFlushDeltaBytes = origThreshold
		mu.Lock()
		store = NetStatic{}
		staticCache = nil
		lastCounters = map[string]struct{ Tx, Rx uint64 }{}
		dirtyDeltaBytes = 0
		mu.Unlock()
	})

	dir := t.TempDir()
	SaveFilePath = filepath.Join(dir, "net_static.json")
	DefaultFlushDeltaBytes = 1024

	mu.Lock()
	store = NetStatic{Interfaces: map[string][]TrafficData{}}
	staticCache = map[string][]TrafficData{}
	config = NetStaticConfig{
		DataPreserveDay: 31,
		DetectInterval:  2,
		SaveInterval:    600,
		Nics:            []string{"eth0"},
	}
	lastCounters = map[string]struct{ Tx, Rx uint64 }{
		"eth0": {Tx: 1000, Rx: 1000},
	}
	dirtyDeltaBytes = 0

	// Helper simulating sample accumulation and threshold flush logic
	applySample := func(curTx, curRx uint64, ts uint64) {
		prev := lastCounters["eth0"]
		dtx := safeDelta(curTx, prev.Tx)
		drx := safeDelta(curRx, prev.Rx)
		if dtx > 0 || drx > 0 {
			staticCache["eth0"] = append(staticCache["eth0"], TrafficData{Timestamp: ts, Tx: dtx, Rx: drx})
			dirtyDeltaBytes += dtx + drx
		}
		lastCounters["eth0"] = struct{ Tx, Rx uint64 }{Tx: curTx, Rx: curRx}
		if dirtyDeltaBytes >= DefaultFlushDeltaBytes {
			flushCacheLocked(ts)
			purgeExpiredLocked()
			if err := saveToFileLocked(); err == nil {
				dirtyDeltaBytes = 0
			}
		}
	}

	// Below threshold: should stay in cache without writing SaveFilePath.
	applySample(1200, 1200, 1700000001)
	if _, err := os.Stat(SaveFilePath); !os.IsNotExist(err) {
		mu.Unlock()
		t.Fatalf("expected no disk flush below threshold, err=%v", err)
	}

	// Crossing threshold: must flush immediately to SaveFilePath and reset dirtyDeltaBytes.
	applySample(2200, 2200, 1700000005)
	if dirtyDeltaBytes != 0 {
		mu.Unlock()
		t.Fatalf("expected dirtyDeltaBytes reset to 0 after flush, got %d", dirtyDeltaBytes)
	}
	mu.Unlock()

	if _, err := os.Stat(SaveFilePath); err != nil {
		t.Fatalf("expected disk file %s after crossing flush threshold: %v", SaveFilePath, err)
	}
	_ = gnet.IOCountersStat{}
}
