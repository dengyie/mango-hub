package notifier

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/dengyie/mangohub/hub/internal/metricstore"
	"github.com/dengyie/mangohub/hub/pkg/metric"
	logger "github.com/dengyie/mangohub/hub/utils/log"
)

const (
	trafficWindowSlots      = 1440 // 24h * 60m
	maxTrafficSampleRateBps = int64(2) << 30
)

type trafficMinuteBucket struct {
	minuteEpoch int64
	upBytes     int64
	downBytes   int64
}

// TrafficWindowStats summarizes rolling traffic sums and latest observed interface speeds.
type TrafficWindowStats struct {
	Initialized     bool      `json:"initialized"`
	Up10m           int64     `json:"up_10m"`
	Down10m         int64     `json:"down_10m"`
	Up1h            int64     `json:"up_1h"`
	Down1h          int64     `json:"down_1h"`
	Up24h           int64     `json:"up_24h"`
	Down24h         int64     `json:"down_24h"`
	CurrentUpRate   int64     `json:"current_up_rate"`
	CurrentDownRate int64     `json:"current_down_rate"`
	LastTotalUp     int64     `json:"last_total_up"`
	LastTotalDown   int64     `json:"last_total_down"`
	LastAt          time.Time `json:"last_at"`
}

type clientTrafficSeries struct {
	initialized   bool
	lastAt        time.Time
	lastTotalUp   int64
	lastTotalDown int64
	lastUpRate    int64
	lastDownRate  int64
	slots         [trafficWindowSlots]trafficMinuteBucket
}

// TrafficWindowTracker maintains per-client 24h rolling 1-minute traffic buckets in memory.
type TrafficWindowTracker struct {
	mu      sync.RWMutex
	clients map[string]*clientTrafficSeries
}

func NewTrafficWindowTracker() *TrafficWindowTracker {
	return &TrafficWindowTracker{
		clients: make(map[string]*clientTrafficSeries),
	}
}

// Observe ingests a client's cumulative counters and instantaneous rates.
// Duplicate calls with the same or older timestamp are ignored so both live ingestion
// and periodic checks can call Observe safely without double-counting.
func (t *TrafficWindowTracker) Observe(uuid string, now time.Time, totalUp, totalDown, rateUp, rateDown int64) {
	if uuid == "" {
		return
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	series := t.clients[uuid]
	if series == nil {
		series = &clientTrafficSeries{}
		t.clients[uuid] = series
	}

	if !series.initialized {
		series.initialized = true
		series.lastAt = now
		series.lastTotalUp = totalUp
		series.lastTotalDown = totalDown
		series.lastUpRate = rateUp
		series.lastDownRate = rateDown
		return
	}

	if !now.After(series.lastAt) {
		return
	}

	dt := now.Sub(series.lastAt).Seconds()
	prevUp := series.lastTotalUp
	prevDown := series.lastTotalDown

	series.lastAt = now
	series.lastTotalUp = totalUp
	series.lastTotalDown = totalDown
	series.lastUpRate = rateUp
	series.lastDownRate = rateDown

	upDelta := metricstore.TrafficCounterDelta(totalUp, prevUp)
	downDelta := metricstore.TrafficCounterDelta(totalDown, prevDown)

	maxAllow := maxTrafficSampleRateBps * 5
	if dt > 1 {
		maxAllow = int64(dt * float64(maxTrafficSampleRateBps))
	}
	if upDelta > maxAllow {
		logger.Warnf("traffic-guard", "ignoring anomalous upload jump for %s: delta=%d dt=%.2fs", uuid, upDelta, dt)
		upDelta = 0
	}
	if downDelta > maxAllow {
		logger.Warnf("traffic-guard", "ignoring anomalous download jump for %s: delta=%d dt=%.2fs", uuid, downDelta, dt)
		downDelta = 0
	}

	minEpoch := now.Unix() / 60
	addBucketDelta(series, minEpoch, upDelta, downDelta)
}

func addBucketDelta(series *clientTrafficSeries, minEpoch int64, upDelta, downDelta int64) {
	idx := int(((minEpoch % trafficWindowSlots) + trafficWindowSlots) % trafficWindowSlots)
	slot := &series.slots[idx]
	if slot.minuteEpoch != minEpoch {
		*slot = trafficMinuteBucket{minuteEpoch: minEpoch}
	}
	slot.upBytes += upDelta
	slot.downBytes += downDelta
}

// SeedBucket adds historical traffic bytes into the minute ring buffer (used during startup backfill).
func (t *TrafficWindowTracker) SeedBucket(uuid string, ts time.Time, span time.Duration, upBytes, downBytes int64) {
	if uuid == "" || (upBytes <= 0 && downBytes <= 0) {
		return
	}
	mins := int(span / time.Minute)
	if mins < 1 {
		mins = 1
	}
	if mins > trafficWindowSlots {
		mins = trafficWindowSlots
	}

	startMin := ts.UTC().Unix() / 60
	perUp := upBytes / int64(mins)
	remUp := upBytes % int64(mins)
	perDown := downBytes / int64(mins)
	remDown := downBytes % int64(mins)

	t.mu.Lock()
	defer t.mu.Unlock()
	series := t.clients[uuid]
	if series == nil {
		series = &clientTrafficSeries{}
		t.clients[uuid] = series
	}
	for i := 0; i < mins; i++ {
		u := perUp
		if i == 0 {
			u += remUp
		}
		d := perDown
		if i == 0 {
			d += remDown
		}
		addBucketDelta(series, startMin+int64(i), u, d)
	}
}

// Stats returns rolling sums over 10m, 1h, and 24h ending at now.
func (t *TrafficWindowTracker) Stats(uuid string, now time.Time) TrafficWindowStats {
	now = now.UTC()
	curMin := now.Unix() / 60

	t.mu.RLock()
	defer t.mu.RUnlock()

	series := t.clients[uuid]
	if series == nil {
		return TrafficWindowStats{}
	}

	out := TrafficWindowStats{
		Initialized:     series.initialized,
		CurrentUpRate:   series.lastUpRate,
		CurrentDownRate: series.lastDownRate,
		LastTotalUp:     series.lastTotalUp,
		LastTotalDown:   series.lastTotalDown,
		LastAt:          series.lastAt,
	}
	for i := range series.slots {
		slot := series.slots[i]
		if slot.minuteEpoch <= 0 {
			continue
		}
		ageMin := curMin - slot.minuteEpoch
		if ageMin < 0 || ageMin >= trafficWindowSlots {
			continue
		}
		out.Up24h += slot.upBytes
		out.Down24h += slot.downBytes
		if ageMin < 60 {
			out.Up1h += slot.upBytes
			out.Down1h += slot.downBytes
		}
		if ageMin < 10 {
			out.Up10m += slot.upBytes
			out.Down10m += slot.downBytes
		}
	}
	return out
}

// SustainedExceeds returns true when average throughput over `minutes` reaches `rateBps`
// AND at least `minutes` buckets had active traffic >= 25% of `rateBps`.
// When the current minute bucket is < 20s old, we also evaluate the just-completed
// `minutes` full buckets ([1..minutes]) to avoid a blind spot at the start of each minute.
func (t *TrafficWindowTracker) SustainedExceeds(uuid string, now time.Time, direction string, rateBps int64, minutes int) (bool, int64) {
	if uuid == "" || rateBps <= 0 || minutes <= 0 {
		return false, 0
	}
	if minutes > trafficWindowSlots-1 {
		minutes = trafficWindowSlots - 1
	}
	now = now.UTC()
	curMin := now.Unix() / 60
	secIntoMin := now.Unix() % 60
	minActiveBucketBytes := (rateBps * 60) / 4

	t.mu.RLock()
	defer t.mu.RUnlock()

	series := t.clients[uuid]
	if series == nil {
		return false, 0
	}

	evalWindow := func(minAge, maxAge int64) (bool, int64) {
		var totalBytes int64
		activeBuckets := 0
		for i := range series.slots {
			slot := series.slots[i]
			if slot.minuteEpoch <= 0 {
				continue
			}
			ageMin := curMin - slot.minuteEpoch
			if ageMin < minAge || ageMin > maxAge {
				continue
			}
			v := computeUsedByType(strings.ToLower(direction), slot.upBytes, slot.downBytes)
			totalBytes += v
			if v >= minActiveBucketBytes {
				activeBuckets++
			}
		}
		avgRate := totalBytes / int64(minutes*60)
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

func (t *TrafficWindowTracker) Delete(uuid string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.clients, uuid)
}

func (t *TrafficWindowTracker) Clear() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.clients = make(map[string]*clientTrafficSeries)
}

// SeedFromMetricStore backfills up to 24h of traffic.up and traffic.down from metricstore
// so Hub restarts do not lose rolling 1h/24h traffic awareness.
func (t *TrafficWindowTracker) SeedFromMetricStore(ctx context.Context) error {
	return t.SeedFromStore(ctx, metricstore.GetStore())
}

// SeedFromStore backfills up to 24h of traffic.up and traffic.down from a given metric.Store.
func (t *TrafficWindowTracker) SeedFromStore(ctx context.Context, s *metric.Store) error {
	if s == nil {
		return nil
	}
	now := time.Now().UTC()
	start := now.Add(-24 * time.Hour)
	interval := s.CompatibleSeriesInterval(start, now, time.Minute)
	if interval < time.Minute {
		interval = time.Minute
	}

	res, err := s.SeriesBatch(ctx, metric.BatchSeriesQuery{
		Specs: []metric.BatchSeriesSpec{
			{
				MetricName:     metricstore.MetricTrafficUp,
				Aggregations:   []metric.Aggregation{metric.AggSum},
				Interval:       interval,
				PreserveSeries: true,
			},
			{
				MetricName:     metricstore.MetricTrafficDown,
				Aggregations:   []metric.Aggregation{metric.AggSum},
				Interval:       interval,
				PreserveSeries: true,
			},
		},
		Start: start,
		End:   now,
		Order: metric.OrderAsc,
	}, now)
	if err != nil {
		return err
	}

	seededPoints := 0
	for _, p := range res.Values[metricstore.MetricTrafficUp][metric.AggSum] {
		if p.EntityID != "" && p.Value > 0 {
			t.SeedBucket(p.EntityID, p.Bucket, interval, int64(p.Value), 0)
			seededPoints++
		}
	}
	for _, p := range res.Values[metricstore.MetricTrafficDown][metric.AggSum] {
		if p.EntityID != "" && p.Value > 0 {
			t.SeedBucket(p.EntityID, p.Bucket, interval, 0, int64(p.Value))
			seededPoints++
		}
	}
	if seededPoints > 0 {
		logger.Infof("traffic-guard", "seeded %d rolling traffic buckets from metric store (interval=%s)", seededPoints, interval)
	}
	return nil
}
