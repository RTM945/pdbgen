package dbpool

import (
	"slices"
	"sync/atomic"
	"time"
)

// Histogram 是一组耗时的分布快照，形状和 Prometheus 的 histogram 一样：桶是累计的，边界固定。
type Histogram struct {
	Count   uint64        // 总次数
	Sum     time.Duration // 总耗时
	Buckets []Bucket      // 按 Le 从小到大；比最大的 Le 还慢的只算在 Count 里
}

// Bucket 是耗时不超过 Le 的次数（包含更小的桶）。
type Bucket struct {
	Le    time.Duration
	Count uint64
}

// histogramBounds 是各桶的上界：一次往返大约 1ms，默认的事务预算是几秒。
var histogramBounds = [...]time.Duration{
	time.Millisecond, 2 * time.Millisecond, 5 * time.Millisecond,
	10 * time.Millisecond, 20 * time.Millisecond, 50 * time.Millisecond,
	100 * time.Millisecond, 200 * time.Millisecond, 500 * time.Millisecond,
	time.Second, 2 * time.Second, 5 * time.Second, 10 * time.Second,
}

// histogram 由执行 Procedure 的各个 goroutine 不加锁地累加、ReadStats 读取，所以是 atomic。
type histogram struct {
	sum    atomic.Int64                            // 纳秒
	counts [len(histogramBounds) + 1]atomic.Uint64 // 每个桶自己的次数（不累计），最后一个是超过所有上界的
}

func (h *histogram) observe(d time.Duration) {
	i, _ := slices.BinarySearch(histogramBounds[:], d)
	h.counts[i].Add(1)
	h.sum.Add(int64(d))
}

// snapshot 逐个读计数，和正在进行的 observe 之间不是一个整体：Sum 可能比 Count 差最近的一两次。
func (h *histogram) snapshot() Histogram {
	s := Histogram{Sum: time.Duration(h.sum.Load()), Buckets: make([]Bucket, len(histogramBounds))}
	for i, le := range histogramBounds {
		s.Count += h.counts[i].Load()
		s.Buckets[i] = Bucket{Le: le, Count: s.Count}
	}
	s.Count += h.counts[len(histogramBounds)].Load()
	return s
}
