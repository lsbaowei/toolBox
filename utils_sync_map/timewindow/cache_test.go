package timewindow

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newTestRing(t *testing.T, cfg Config) *TimeWindow {
	t.Helper()
	cfg.DisableCleanup = true
	if cfg.Horizon == 0 {
		cfg.Horizon = DefaultHorizon
	}
	d := New(cfg)
	t.Cleanup(d.Close)
	return d
}

func TestTimeWindowStoreLoadDelete(t *testing.T) {
	d := newTestRing(t, Config{})
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano()
	d.setNowFn(func() int64 { return base })

	d.Store("a", "v1", 10*time.Minute)
	got, ok := d.Load("a")
	if !ok || got != "v1" {
		t.Fatalf("Load got=%v ok=%v", got, ok)
	}

	d.Store("a", "v2", 10*time.Minute)
	got, ok = d.Load("a")
	if !ok || got != "v2" {
		t.Fatalf("after update Load got=%v ok=%v", got, ok)
	}

	d.Delete("a")
	if _, ok := d.Load("a"); ok {
		t.Fatal("expected missing after Delete")
	}
}

func TestTimeWindowTTLZeroDeletes(t *testing.T) {
	d := newTestRing(t, Config{})
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano()
	d.setNowFn(func() int64 { return base })

	d.Store("a", 1, time.Minute)
	d.Store("a", 2, 0)
	if _, ok := d.Load("a"); ok {
		t.Fatal("ttl<=0 should delete")
	}
}

func TestTimeWindowTTLOverHorizonIsClamped(t *testing.T) {
	d := newTestRing(t, Config{Horizon: 6 * time.Hour})
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano()
	d.setNowFn(func() int64 { return base })

	d.Store("far", "v", 10*time.Hour)
	raw, ok := d.m1.Load("far")
	if !ok {
		t.Fatal("missing entry")
	}
	entry := raw.(*Entry)
	ttl := time.Duration(entry.ExpireAt - base)
	baseTTL, span := clampBounds(d.horizon)
	if ttl < baseTTL || ttl >= baseTTL+span {
		t.Fatalf("clamped ttl=%v want in [%v, %v)", ttl, baseTTL, baseTTL+span)
	}
	// 落桶应在 horizon 内。
	current := d.slotID(base)
	if entry.MinuteID > current+d.horizonSlots() {
		t.Fatalf("MinuteID=%d beyond horizon", entry.MinuteID)
	}
}

func TestTimeWindowPrefcreatesHorizonBuckets(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano()
	d := New(Config{
		DisableCleanup: true,
		Horizon:        6 * time.Hour,
		Now:            func() int64 { return base },
	})
	t.Cleanup(d.Close)

	current := d.slotID(base)
	wantUntil := current + d.horizonSlots()
	if got := d.createdUntil.Load(); got != wantUntil {
		t.Fatalf("createdUntil=%d want %d", got, wantUntil)
	}
	if d.getBucket(current+1) == nil {
		t.Fatal("missing first future bucket")
	}
	if d.getBucket(wantUntil) == nil {
		t.Fatal("missing horizon end bucket")
	}
	if d.getBucket(wantUntil+1) != nil {
		t.Fatal("should not create beyond horizon")
	}
}

func TestTimeWindowWipeExpiredBucket(t *testing.T) {
	d := newTestRing(t, Config{})
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano()
	var now atomic.Int64
	now.Store(base)
	d.setNowFn(func() int64 { return now.Load() })

	d.Store("k", "v", 2*time.Minute)
	raw, _ := d.m1.Load("k")
	minuteID := raw.(*Entry).MinuteID

	// 整分钟还没过：不能清这个桶。
	now.Store(base + int64(2*time.Minute))
	d.cleanupExpiredBuckets()
	if _, ok := d.Load("k"); !ok {
		t.Fatal("bucket minute not fully passed yet")
	}

	// 进入下一分钟后，该时间窗桶整桶可删。
	now.Store(base + int64(3*time.Minute))
	d.cleanupExpiredBuckets()
	if _, ok := d.Load("k"); ok {
		t.Fatal("expected expired bucket wiped")
	}
	if d.getBucket(minuteID) != nil {
		t.Fatal("expired bucket should be removed")
	}
}

func TestTimeWindowStaleIndexDoesNotDeleteNewEntry(t *testing.T) {
	d := newTestRing(t, Config{})
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano()
	var now atomic.Int64
	now.Store(base)
	d.setNowFn(func() int64 { return now.Load() })

	d.Store("k", "old", 2*time.Minute)
	raw1, _ := d.m1.Load("k")
	old := raw1.(*Entry)

	d.Store("k", "new", 30*time.Minute)

	now.Store(base + int64(3*time.Minute))
	if b := d.getBucket(old.MinuteID); b != nil {
		d.wipeBucket(old.MinuteID, b)
	}
	got, ok := d.Load("k")
	if !ok || got != "new" {
		t.Fatalf("stale wipe corrupted data: got=%v ok=%v", got, ok)
	}
}

func TestTimeWindowExtendHorizon(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano()
	var now atomic.Int64
	now.Store(base)
	d := New(Config{
		DisableCleanup: true,
		Horizon:        12 * time.Hour,
		Now:            func() int64 { return now.Load() },
	})
	t.Cleanup(d.Close)

	before := d.createdUntil.Load()
	now.Store(base + int64(10*time.Minute))
	d.extendHorizon()
	after := d.createdUntil.Load()
	if after <= before {
		t.Fatalf("createdUntil did not advance: before=%d after=%d", before, after)
	}
	if d.getBucket(after) == nil {
		t.Fatal("new horizon end bucket missing")
	}
}

func TestTimeWindowConcurrentStoreLoad(t *testing.T) {
	d := newTestRing(t, Config{KeyLockShards: 32})
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano()
	d.setNowFn(func() int64 { return base })

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := i % 8
			for n := 0; n < 200; n++ {
				d.Store(key, n, time.Minute)
				_, _ = d.Load(key)
				if n%17 == 0 {
					d.Delete(key)
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestTimeWindowHorizonLimits(t *testing.T) {
	low := New(Config{DisableCleanup: true, Horizon: time.Hour})
	t.Cleanup(low.Close)
	if low.horizon != MinHorizon {
		t.Fatalf("horizon=%v want %v", low.horizon, MinHorizon)
	}

	high := New(Config{DisableCleanup: true, Horizon: 30 * 24 * time.Hour})
	t.Cleanup(high.Close)
	if high.horizon != MaxHorizon {
		t.Fatalf("horizon=%v want %v", high.horizon, MaxHorizon)
	}
	if high.horizonSlots() != int64(MaxHorizon/BucketDuration) {
		t.Fatalf("slots=%d", high.horizonSlots())
	}
}

func TestTimeWindowTTLOverWeekSpreadsAcrossLastDay(t *testing.T) {
	d := newTestRing(t, Config{Horizon: MaxHorizon})
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano()
	d.setNowFn(func() int64 { return base })

	d.Store("far", "v", 30*24*time.Hour)
	raw, ok := d.m1.Load("far")
	if !ok {
		t.Fatal("missing entry")
	}
	ttl := time.Duration(raw.(*Entry).ExpireAt - base)
	baseTTL, span := clampBounds(MaxHorizon)
	if ttl < baseTTL || ttl >= baseTTL+span {
		t.Fatalf("clamped ttl=%v want in [%v, %v)", ttl, baseTTL, baseTTL+span)
	}
}

func TestTimeWindowDefaultConfig(t *testing.T) {
	d := New(Config{DisableCleanup: true})
	t.Cleanup(d.Close)
	if d.bucketDuration != BucketDuration {
		t.Fatalf("bucketDuration=%v", d.bucketDuration)
	}
	if d.horizon != DefaultHorizon {
		t.Fatalf("horizon=%v", d.horizon)
	}
	if d.tickInterval != DefaultTickInterval {
		t.Fatalf("tickInterval=%v", d.tickInterval)
	}
}
