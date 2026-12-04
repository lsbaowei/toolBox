# 时间分桶缓存

`utils_sync_map` 提供两种面向读多写少场景的进程内缓存。两者都用双 `sync.Map` 把业务数据和过期索引分开：业务 `Load` 只访问数据表，后台协程按时间桶回收过期数据，避免对业务表做全量 `Range`。

| 包 | 类型 | 适用场景 |
| --- | --- | --- |
| [`timewindow`](timewindow) | `TimeWindow` | 绝对时间窗桶；整分钟过后整桶删除，不必逐 key 判断过期 |
| [`minutering`](minutering) | `MinuteRing` | 固定 60 个环形桶；每拍顺序清一格，桶内可能仍有未过期 key |

`README_task_1.md`、`README_task_2.md` 是早期草案。task 1 的固定环加全桶扫描（原 `durationring`）已删除，由 `timewindow` 取代。

## 共同语义

- `Store(key, value, ttl)` 写入数据。`ttl <= 0` 时等价于 `Delete`。
- `Load` 只读业务表，不查过期索引，也不加分片锁。
- 过期是异步的：到达过期时间后，在后台清理完成前，`Load` 仍可能读到该数据。
- 每次 `Store` 创建新的不可变 `Entry`。同一 key 更新 TTL 时不主动迁移旧索引，旧索引由清理回收，不会误删新数据。
- 同一 key 的 `Store`、`Delete` 与清理通过分片锁串行化；`Load` 不参与这把锁。
- `key` 必须是可比较类型，要求与 `sync.Map` 相同。
- `New` 会启动后台清理协程，使用结束后调用 `Close`。`Close` 可安全多次调用。

## timewindow

绝对时间窗：固定每分钟一个桶。`Horizon` 是预创建的未来窗口，允许 6 小时～7 天，默认 6 小时。小于 6 小时按 6 小时，大于 7 天按 7 天。后台按分钟补建新桶，并删除已经整分钟过去的桶。

key 按过期时间落入对应绝对分钟桶。TTL 超过窗口时，伪随机落在 `[窗口 - 窗口/10, 窗口)`，避免堆在最后一个桶同时过期。某一分钟彻底结束后，该桶内原始数据全部过期，清理时整桶删除，不必对每条 key 再判断 `now >= ExpireAt`。仍用分片锁核对 `m1`，避免误删已更新 TTL 的新数据。

默认配置：

| 配置 | 默认值 |
| --- | --- |
| 桶宽 | 固定 `time.Minute` |
| `Horizon` | `6 * time.Hour`，允许 6 小时～7 天 |
| `TickInterval` | `time.Minute` |
| `KeyLockShards` | 256 |

```go
package main

import (
	"fmt"
	"time"

	"github.com/lsbaowei/toolBox/utils_sync_map/timewindow"
)

func main() {
	cache := timewindow.New(timewindow.Config{})
	defer cache.Close()

	cache.Store("user:1", "alice", 30*time.Minute)

	if value, ok := cache.Load("user:1"); ok {
		fmt.Println(value)
	}

	cache.Delete("user:1")
}
```

## minutering

固定 60 个物理 Bucket。每个桶覆盖的时间等于 `CleanupTick`，默认 1 分钟。过期时间按这个跨度取槽，key 放进过期槽的下一格。清理指针也按同一跨度每拍走一格，无阻塞时扫到该桶，key 已经过期，这一拍就能删掉。过期后最多再留一个清理间隔。

后台仍按顺序推进，每拍只清一个桶。9 号桶清完被卡住，恢复后下一拍清 10 号，不跳到当前时间槽，也不一次补扫中间所有桶。

清理顺序只由这一个协程上的 `nextSlot` 决定，不另加调度锁，也没有「补扫到哪了」的共享状态，因此这条路径上没有竞态。同一时刻清理只接触一个桶里的 key，和 `Store`、`Delete` 抢分片锁的范围也只限于这一个桶。`Load` 仍然不参与这把锁。

写入时用 `过期时间 / CleanupTick` 得到过期槽，再加 1 作为落入的桶。真正是否删除仍看 `ExpireAt`。环形桶里同一物理槽会叠多轮数据，所以 `Range` 时必须逐 key 判断是否过期。

默认配置：

| 配置 | 默认值 |
| --- | --- |
| `BucketCount` | 60（固定） |
| 桶跨度 | 等于 `CleanupTick`，默认 1 分钟 |
| `CleanupTick` | `time.Minute` |
| `KeyLockShards` | 256 |

进程启动时默认先把 60 个 Bucket 各扫一遍。

```go
package main

import (
	"fmt"
	"time"

	"github.com/lsbaowei/toolBox/utils_sync_map/minutering"
)

func main() {
	cache := minutering.New(minutering.Config{})
	defer cache.Close()

	cache.Store("user:1", "alice", 30*time.Minute)

	if value, ok := cache.Load("user:1"); ok {
		fmt.Println(value)
	}

	cache.Delete("user:1")
}
```

## 不一致之处与适用场景

业务读写路径一致：`Load` 只读 `m1`，`Store` / `Delete` 持分片锁同时改业务表和过期索引。下面只列清理路径上真正不同的地方。

### 桶模型

| | `timewindow` | `minutering` |
| --- | --- | --- |
| 桶数量 | 不固定：预建未来 `Horizon`，过期后整桶删除 | 固定 60 个，环形复用 |
| 桶含义 | 绝对时间窗（默认每分钟一桶） | 物理槽 `绝对槽 % 60` |
| 超长 TTL | 压进窗口末尾 10% | 可跨多圈，靠 `ExpireAt` 判断 |
| 清理对象 | 已经整分钟过去的桶 | 顺序上的下一个物理槽 |

### 清理时要不要逐 key 判断过期

`timewindow`：整分钟过去后，该桶内原始数据全部过期，整桶删除。仍核对 `m1`，防止误删已改 TTL 的新数据，但不再逐条做 `now >= ExpireAt`。

`minutering`：环形槽会叠多轮数据，`Range` 时必须逐 key 看是否过期；未到期的保留，等下一圈。

### 调度方式

| | `timewindow` | `minutering` |
| --- | --- | --- |
| 每次清理 | 找出所有已过期的绝对分钟桶，整桶擦掉 | 每拍只清顺序上的下一个桶 |
| 默认节奏 | `TickInterval` = 1 分钟：补建新桶 + 清过期桶 | `CleanupTick` = 1 分钟，约 60 分钟走完一轮 |
| 预创建 | `Horizon` 为 6 小时～7 天，默认 6 小时 | 固定 60 个槽，启动时可全扫一遍 |
| 清理延迟 | 过期后最多再留不到一个分钟桶 + 一次 tick | 无阻塞时，过期后最多再留一个 `CleanupTick` |

### 适用场景

**用 `timewindow`：**

- 希望清理时少做判断：整桶过期后直接删，不必在桶内逐 key 比 `ExpireAt`。
- TTL 大多落在配置的时间窗内。窗口可设 6 小时～7 天。更长的 TTL 会伪随机落在窗口末尾 10%，避免同时堆在最后一个桶过期。
- 能接受按绝对时间窗预建一批桶。默认 6 小时约 360 个空桶，7 天约 1 万个。

**用 `minutering`：**

- 希望固定 60 个槽、内存结构稳定，不随时间窗增减桶。
- 需要按原始 TTL 保留超过时间窗的数据。`timewindow` 会把更长的 TTL 压进窗口末尾 10%。
- 清理协程被拖慢时，按原顺序接着清下一格，每拍仍只清一个桶。

两种实现都不提供条数或内存上限。只写入、长期不让清理跑完时，进程内存会持续增长。

## 测试

```shell
go test -race ./utils_sync_map/...
```

和 `sync.Map` 的读取、写入、混合负载对比见 [README_benchmark.md](README_benchmark.md)。并发读取与 `sync.Map` 持平，后台清理不拖慢 `Load`；写入更慢，读多写少时差距只来自写入。
