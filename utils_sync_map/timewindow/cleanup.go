package timewindow

import (
	"runtime"
	"time"
)

// cleanupYieldEvery 连续从 m1 删除这么多个 key 后让出一次调度。
const cleanupYieldEvery = 64

func (d *TimeWindow) maintainLoop() {
	defer close(d.doneCh)

	// 启动时先清掉已经整分钟过去的桶。
	d.cleanupExpiredBuckets()

	ticker := time.NewTicker(d.tickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-d.stopCh:
			return
		case <-ticker.C:
			d.extendHorizon()
			d.cleanupExpiredBuckets()
		}
	}
}

// extendHorizon 把预创建窗口推进到「当前槽 + Horizon」。
func (d *TimeWindow) extendHorizon() {
	current := d.slotID(d.nowNano())
	wantUntil := current + d.horizonSlots()
	from := d.createdUntil.Load() + 1
	if from > wantUntil {
		return
	}
	d.ensureBuckets(from, wantUntil)
	d.createdUntil.Store(wantUntil)
}

// cleanupExpiredBuckets 删除绝对槽已经整段过去的桶。
//
// 桶是按过期时间窗落入的：这一分钟彻底结束后，桶内原始数据全部过期，
// 不再逐 key 判断 now >= ExpireAt。仍用分片锁核对 m1，避免误删 TTL 已更新的新数据。
func (d *TimeWindow) cleanupExpiredBuckets() {
	current := d.slotID(d.nowNano())

	type expired struct {
		id int64
		b  *bucket
	}
	var list []expired
	d.buckets.Range(func(key, value any) bool {
		id, ok := key.(int64)
		if !ok || id >= current {
			return true
		}
		b, ok := value.(*bucket)
		if !ok || b == nil {
			d.buckets.Delete(key)
			return true
		}
		list = append(list, expired{id: id, b: b})
		return true
	})

	for _, item := range list {
		select {
		case <-d.stopCh:
			return
		default:
		}
		d.wipeBucket(item.id, item.b)
		runtime.Gosched()
	}
}

func (d *TimeWindow) wipeBucket(minuteID int64, b *bucket) {
	deleted := 0
	b.items.Range(func(key, value any) bool {
		if deleted >= cleanupYieldEvery {
			runtime.Gosched()
			deleted = 0
		}

		expireAt, ok := value.(int64)
		if !ok {
			b.items.Delete(key)
			return true
		}

		lock := d.getKeyLock(key)
		lock.Lock()
		defer lock.Unlock()

		curExpire, ok := b.items.Load(key)
		if !ok {
			return true
		}
		curExpireAt, ok := curExpire.(int64)
		if !ok || curExpireAt != expireAt {
			return true
		}

		raw, exists := d.m1.Load(key)
		if !exists {
			compareAndDeleteMap(&b.items, key, expireAt)
			return true
		}
		entry, ok := raw.(*Entry)
		if !ok || entry == nil {
			compareAndDeleteMap(&b.items, key, expireAt)
			return true
		}

		// TTL 已更新到别的时间窗：只回收旧索引。
		if entry.MinuteID != minuteID || entry.ExpireAt != expireAt {
			compareAndDeleteMap(&b.items, key, expireAt)
			return true
		}

		// 整分钟已过，桶内数据按设计全部过期，直接删 m1。
		compareAndDeleteMap(&d.m1, key, entry)
		compareAndDeleteMap(&b.items, key, expireAt)
		deleted++
		return true
	})

	d.buckets.Delete(minuteID)
}
