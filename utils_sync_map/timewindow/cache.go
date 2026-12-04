// Package timewindow 实现「绝对时间窗桶」的双 sync.Map 缓存。
//
// 与 minutering（固定 60 个环形桶）不同：
//   - 每分钟一个绝对桶，桶数量随时间窗增长，不是环形复用；
//   - 时间窗可配置，限制在 6 小时～7 天，默认 6 小时，并定时向前补建；
//   - TTL 超过时间窗时，伪随机落在窗口末尾 10%，避免堆在最后一个桶；
//   - 整分钟过去后，该桶内数据全部过期，后台整桶删除，不必逐 key 判断是否过期。
package timewindow

import (
	"fmt"
	"hash/maphash"
	"math/rand"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// BucketDuration 固定每分钟一个桶。
	BucketDuration = time.Minute
	// MinHorizon 时间窗下限。
	MinHorizon = 6 * time.Hour
	// MaxHorizon 时间窗上限。
	MaxHorizon = 7 * 24 * time.Hour
	// DefaultHorizon 默认时间窗，与下限相同。
	DefaultHorizon = MinHorizon
	// DefaultTickInterval 默认补建新桶与清理过期桶的节奏。
	DefaultTickInterval = time.Minute
	// DefaultKeyLockShards 默认 KEY 分片锁数量。
	DefaultKeyLockShards = 256
)

var hashSeed = maphash.MakeSeed()

// Config 为 TimeWindow 的可调参数。零值字段在 New 时填入默认值。
type Config struct {
	// Horizon 预创建的未来时间窗。小于 6 小时按 6 小时，大于 7 天按 7 天。
	// 零值使用 6 小时。桶宽固定为 1 分钟。
	Horizon time.Duration
	// TickInterval 补建新桶与清理过期桶的间隔，默认 1 分钟。
	TickInterval  time.Duration
	KeyLockShards int
	// Now 可选时钟；测试可注入。
	Now func() int64
	// DisableCleanup 为 true 时不启动后台协程（仅测试用）。
	DisableCleanup bool
}

// Entry 是 m1 中保存的不可变业务条目。
type Entry struct {
	Value    any
	ExpireAt int64 // UnixNano
	MinuteID int64 // 绝对分钟槽编号
}

type bucket struct {
	minuteID int64
	items    sync.Map // key -> int64(expireAt)
}

// TimeWindow 是绝对时间窗分桶缓存。
type TimeWindow struct {
	m1 sync.Map // key -> *Entry

	// buckets: absoluteMinute(int64) -> *bucket
	buckets  sync.Map
	keyLocks []sync.Mutex

	bucketDuration time.Duration
	horizon        time.Duration
	tickInterval   time.Duration

	// createdUntil 是已预创建到的绝对槽（含）。只由后台协程推进。
	createdUntil atomic.Int64

	stopCh    chan struct{}
	doneCh    chan struct{}
	startOnce sync.Once
	stopOnce  sync.Once

	nowFn atomic.Value // stores func() int64
}

// New 按配置创建 TimeWindow，预建未来时间窗，并启动后台协程。
func New(cfg Config) *TimeWindow {
	cfg.Horizon = normalizeHorizon(cfg.Horizon)
	if cfg.TickInterval <= 0 {
		cfg.TickInterval = DefaultTickInterval
	}
	if cfg.KeyLockShards <= 0 {
		cfg.KeyLockShards = DefaultKeyLockShards
	}
	now := cfg.Now
	if now == nil {
		now = func() int64 { return time.Now().UnixNano() }
	}

	d := &TimeWindow{
		keyLocks:       make([]sync.Mutex, cfg.KeyLockShards),
		bucketDuration: BucketDuration,
		horizon:        cfg.Horizon,
		tickInterval:   cfg.TickInterval,
		stopCh:         make(chan struct{}),
		doneCh:         make(chan struct{}),
	}
	d.nowFn.Store(now)

	current := d.slotID(now())
	// 预创建下一槽到 horizon 覆盖的末槽；当前槽不放新写入（见 Store）。
	d.ensureBuckets(current+1, current+d.horizonSlots())
	d.createdUntil.Store(current + d.horizonSlots())

	if !cfg.DisableCleanup {
		d.startOnce.Do(func() {
			go d.maintainLoop()
		})
	} else {
		close(d.doneCh)
	}
	return d
}

// Close 停止后台协程，可安全多次调用。
func (d *TimeWindow) Close() {
	d.stopOnce.Do(func() {
		select {
		case <-d.doneCh:
		default:
			close(d.stopCh)
			<-d.doneCh
		}
	})
}

func (d *TimeWindow) nowNano() int64 {
	return d.nowFn.Load().(func() int64)()
}

func (d *TimeWindow) setNowFn(fn func() int64) {
	d.nowFn.Store(fn)
}

func (d *TimeWindow) slotID(ts int64) int64 {
	return ts / int64(d.bucketDuration)
}

func (d *TimeWindow) horizonSlots() int64 {
	n := int64(d.horizon / d.bucketDuration)
	if n < 1 {
		return 1
	}
	return n
}

// Store 写入业务数据与过期索引。ttl <= 0 时等价于 Delete。
// ttl 超过时间窗时，伪随机落在 [窗口 - 窗口/10, 窗口)。
func (d *TimeWindow) Store(key, value any, ttl time.Duration) {
	if ttl <= 0 {
		d.Delete(key)
		return
	}
	ttl = clampTTL(ttl, d.horizon)

	lock := d.getKeyLock(key)
	lock.Lock()
	defer lock.Unlock()

	now := d.nowNano()
	expireAt := now + int64(ttl)

	current := d.slotID(now)
	expire := d.slotID(expireAt)
	// 不落进当前槽：当前槽可能正在或即将被整桶清掉。
	due := expire
	if due < current+1 {
		due = current + 1
	}
	// 最终兜底：due 不得超过预创建窗口末槽，防止越界。
	maxSlot := current + d.horizonSlots()
	if due > maxSlot {
		due = maxSlot
	}
	// 桶必须先建好再写：后台协程可能还没补建到 due，这里兜底。
	d.ensureBuckets(d.createdUntil.Load()+1, due)

	b := d.getOrCreateBucket(due)
	entry := &Entry{
		Value:    value,
		ExpireAt: expireAt,
		MinuteID: due,
	}
	d.m1.Store(key, entry)
	b.items.Store(key, expireAt)
}

// Load 只访问 m1；异步过期语义下可能读到已过期数据。
func (d *TimeWindow) Load(key any) (any, bool) {
	raw, ok := d.m1.Load(key)
	if !ok {
		return nil, false
	}
	entry, ok := raw.(*Entry)
	if !ok || entry == nil {
		return nil, false
	}
	return entry.Value, true
}

// Delete 删除业务数据，并尝试清理对应时间窗桶中的索引。
func (d *TimeWindow) Delete(key any) {
	lock := d.getKeyLock(key)
	lock.Lock()
	defer lock.Unlock()

	raw, ok := d.m1.Load(key)
	if !ok {
		return
	}
	entry, ok := raw.(*Entry)
	if !ok || entry == nil {
		d.m1.Delete(key)
		return
	}

	compareAndDeleteMap(&d.m1, key, entry)
	if b := d.getBucket(entry.MinuteID); b != nil {
		compareAndDeleteMap(&b.items, key, entry.ExpireAt)
	}
}

func normalizeHorizon(h time.Duration) time.Duration {
	if h <= 0 {
		return DefaultHorizon
	}
	if h < MinHorizon {
		return MinHorizon
	}
	if h > MaxHorizon {
		return MaxHorizon
	}
	return h
}

// clampBounds 把超长 TTL 打散到 [horizon - horizon/10, horizon)。
func clampBounds(horizon time.Duration) (base, span time.Duration) {
	span = horizon / 10
	if span <= 0 {
		span = time.Minute
	}
	base = horizon - span
	return base, span
}

func clampTTL(ttl, horizon time.Duration) time.Duration {
	if ttl <= horizon {
		return ttl
	}
	base, span := clampBounds(horizon)
	return base + time.Duration(rand.Int63n(int64(span)))
}

func (d *TimeWindow) getKeyLock(key any) *sync.Mutex {
	h := hashKey(key)
	return &d.keyLocks[h%uint64(len(d.keyLocks))]
}

func (d *TimeWindow) getBucket(minuteID int64) *bucket {
	raw, ok := d.buckets.Load(minuteID)
	if !ok {
		return nil
	}
	b, _ := raw.(*bucket)
	return b
}

func (d *TimeWindow) getOrCreateBucket(minuteID int64) *bucket {
	if b := d.getBucket(minuteID); b != nil {
		return b
	}
	b := &bucket{minuteID: minuteID}
	actual, _ := d.buckets.LoadOrStore(minuteID, b)
	return actual.(*bucket)
}

func (d *TimeWindow) ensureBuckets(from, to int64) {
	if to < from {
		return
	}
	for id := from; id <= to; id++ {
		d.getOrCreateBucket(id)
	}
}

func hashKey(key any) uint64 {
	switch v := key.(type) {
	case string:
		var h maphash.Hash
		h.SetSeed(hashSeed)
		_, _ = h.WriteString(v)
		return h.Sum64()
	case int:
		return uint64(v)
	case int8:
		return uint64(v)
	case int16:
		return uint64(v)
	case int32:
		return uint64(v)
	case int64:
		return uint64(v)
	case uint:
		return uint64(v)
	case uint8:
		return uint64(v)
	case uint16:
		return uint64(v)
	case uint32:
		return uint64(v)
	case uint64:
		return v
	default:
		var h maphash.Hash
		h.SetSeed(hashSeed)
		_, _ = fmt.Fprintf(&h, "%T:%v", key, key)
		return h.Sum64()
	}
}

func compareAndDeleteMap(m *sync.Map, key, old any) bool {
	cur, ok := m.Load(key)
	if !ok {
		return false
	}
	if !valueEqual(cur, old) {
		return false
	}
	m.Delete(key)
	return true
}

func valueEqual(a, b any) bool {
	switch av := a.(type) {
	case *Entry:
		bv, ok := b.(*Entry)
		return ok && av == bv
	case int64:
		bv, ok := b.(int64)
		return ok && av == bv
	default:
		return a == b
	}
}
