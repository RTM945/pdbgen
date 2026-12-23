package dbpool

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"pdbgen/dbctx"
	"pdbgen/internal/example/ptable"
)

// 基准要连 pdb.xml 里的库，结果主要是往返时间；分配数（allocs/op）和库无关，是客户端的开销。
// 数字记在 docs/design.md 的"开销"里：go test ./dbpool -run '^$' -bench . -benchmem

func benchProcedure(b *testing.B, showSQL bool, logger *slog.Logger, lock func(uid int64) LockSpec) {
	if testInitErr != nil {
		b.Skip(testInitErr)
	}
	cfg := SchemaConfig(testSchema)
	cfg.ShowSQL = showSQL
	Close()
	if err := Open(context.Background(), cfg); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		Close()
		if err := Init(context.Background(), testSchema); err != nil {
			b.Error(err)
		}
	})
	if logger != nil {
		old := sqlLog.Load()
		SetLogger(logger)
		b.Cleanup(func() { SetLogger(old) })
	}

	ctx := b.Context()
	uid := time.Now().UnixNano() + 990
	var id int64
	if err := WithTx(ctx, func(ctx context.Context) error {
		v := ptable.NewGMMail() // lock="none"：不加锁也能改
		ptable.UserGmMailTable.Insert(ctx, v)
		id = v.Id()
		return nil
	}); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		_ = WithTx(context.Background(), func(ctx context.Context) error {
			_, err := dbctx.SQLTxFromCtx(ctx, ptable.DBName).Exec(ctx, `DELETE FROM user_gm_mail WHERE id = $1`, id)
			return err
		})
	})

	opts := ProcedureOptions{}
	if lock != nil {
		opts.Lock = lock(uid)
	}
	var n int64
	b.ReportAllocs()
	for b.Loop() {
		n++
		if err := Procedure(ctx, opts, func(ctx context.Context) error {
			ptable.UserGmMailTable.GetById(ctx, id).SetStartAt(n)
			return nil
		}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkProcedureGetSet 最小的一次 Procedure：BEGIN（带 SET LOCAL）、GetById、SetStartAt、flush 一条 UPDATE、COMMIT，
// 四次往返。
func BenchmarkProcedureGetSet(b *testing.B) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	b.Run("showSQL=false", func(b *testing.B) { benchProcedure(b, false, nil, nil) })
	// showSQL 打开但 handler 只收 Error：Info 级的 SQL 日志不会输出，也不该付格式化的开销
	b.Run("showSQL=true,level=Error", func(b *testing.B) { benchProcedure(b, true, quiet, nil) })
	// 玩家请求的写法：先拿 uid 的 try 锁，多一次往返
	b.Run("TryAdvisoryLock", func(b *testing.B) {
		benchProcedure(b, false, nil, func(uid int64) LockSpec { return TryAdvisoryLock(uid) })
	})
}

// BenchmarkTransaction 客户端的开销（不连库）：登记 n 行、按条件查一次（CheckPredicate）、改其中一部分、flush、结束。
func BenchmarkTransaction(b *testing.B) {
	for _, n := range []int{1, 10, 100, 1000} {
		for _, dirty := range []int{0, 10, 100} {
			if n*dirty%100 != 0 {
				continue // 1 行的 10%
			}
			b.Run(fmt.Sprintf("rows=%d/dirty=%d%%", n, dirty), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					txn := newTransaction(discardTx{})
					ctx := dbctx.WithTransaction(b.Context(), txn)
					for i := range n {
						rec := &rowStub{table: "t", id: int64(i + 1)}
						txn.AddCachedRecord(rec)
						if i*100 < n*dirty {
							rec.dirty = 1
						}
					}
					dbctx.CheckPredicate(ctx, "t", 2)
					if err := txn.flush(ctx); err != nil {
						b.Fatal(err)
					}
					txn.end()
				}
			})
		}
	}
}

// discardTx 是什么都不做的 SQLTx：每条语句都命中一行。
type discardTx struct{ dbctx.SQLTx }

func (discardTx) SendBatch(context.Context, *pgx.Batch) pgx.BatchResults { return discardResults{} }

type discardResults struct{ pgx.BatchResults }

func (discardResults) Exec() (pgconn.CommandTag, error) { return pgconn.NewCommandTag("UPDATE 1"), nil }
func (discardResults) Close() error                     { return nil }

// BenchmarkRequests 连库：并发的玩家请求（try 锁、读一行、改一行），经过 rtt 的网络延迟。
// players=1 时都抢同一把锁；players=1000 时随机挑一个玩家；players=热点 时八成请求落在 5 个玩家上，其余随机。
// ok/s 只数提交成功的，busy% 是没拿到锁的比例，p50 / p95 / p99 是成功的请求的耗时。
func BenchmarkRequests(b *testing.B) {
	for _, rtt := range []time.Duration{0, time.Millisecond} {
		b.Run(fmt.Sprintf("rtt=%v", rtt), func(b *testing.B) {
			openSlow(b, rtt, nil)
			ids := make([]int64, 1000)
			if err := WithTx(b.Context(), func(ctx context.Context) error {
				for i := range ids {
					v := ptable.NewGMMail()
					ptable.UserGmMailTable.Insert(ctx, v)
					ids[i] = v.Id()
				}
				return nil
			}); err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() {
				_, _ = active.Load().pool.Exec(context.Background(), `DELETE FROM user_gm_mail WHERE id = ANY($1)`, ids)
			})
			for _, players := range []struct {
				name string
				pick func() int
			}{
				{"1000", func() int { return rand.IntN(1000) }},
				{"热点", func() int {
					if rand.IntN(10) < 8 {
						return rand.IntN(5)
					}
					return rand.IntN(1000)
				}},
				{"1", func() int { return 0 }},
			} {
				for _, workers := range []int{1, 16, 64, 128} {
					b.Run(fmt.Sprintf("players=%s/goroutines=%d", players.name, workers), func(b *testing.B) {
						benchRequests(b, workers, func() int64 { return ids[players.pick()] })
					})
				}
			}
		})
	}
}

func benchRequests(b *testing.B, workers int, pick func() int64) {
	var mu sync.Mutex
	var costs []time.Duration
	var left atomic.Int64
	left.Store(int64(b.N))
	b.ReportAllocs()
	b.ResetTimer()
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			var mine []time.Duration
			for left.Add(-1) >= 0 {
				id := pick()
				start := time.Now()
				err := Procedure(b.Context(), ProcedureOptions{Lock: TryAdvisoryLock(id)}, func(ctx context.Context) error {
					v := ptable.UserGmMailTable.GetById(ctx, id)
					v.SetStartAt(v.StartAt() + 1)
					return nil
				})
				if err == nil {
					mine = append(mine, time.Since(start))
				} else if !errors.Is(err, ErrAdvisoryLockNotAcquired) {
					b.Error(err)
					return
				}
			}
			mu.Lock()
			defer mu.Unlock()
			costs = append(costs, mine...)
		})
	}
	wg.Wait()
	b.StopTimer()
	if len(costs) == 0 {
		b.Fatal("一次都没有成功")
	}
	slices.Sort(costs)
	for _, p := range []int{50, 95, 99} {
		b.ReportMetric(float64(costs[(len(costs)-1)*p/100].Microseconds()), fmt.Sprintf("p%d-µs", p))
	}
	b.ReportMetric(float64(b.N-len(costs))*100/float64(b.N), "busy%")
	b.ReportMetric(float64(len(costs))/b.Elapsed().Seconds(), "ok/s")
}

// reopenQuiet 换成不记 SQL 日志的配置，结束时换回 pdb.xml 的。
func reopenQuiet(b *testing.B) error {
	cfg := SchemaConfig(testSchema)
	cfg.ShowSQL = false
	Close()
	b.Cleanup(func() {
		Close()
		if err := Init(context.Background(), testSchema); err != nil {
			b.Error(err)
		}
	})
	return Open(context.Background(), cfg)
}

// BenchmarkFormatSQL SQL 日志格式化一条语句的开销（不连库）。
func BenchmarkFormatSQL(b *testing.B) {
	const q = `UPDATE "public"."user_red_envelope" SET "today_count" = $1, "total" = $2 WHERE "id" = $3`
	args := []any{int32(3), int32(4), int64(434)}
	b.ReportAllocs()
	for b.Loop() {
		_ = formatSQL(q, args)
	}
}

// BenchmarkRows 一次 Procedure 处理很多行（连库）：读、按主键重复读、改、插入、改了再回滚。
func BenchmarkRows(b *testing.B) {
	if err := reopenQuiet(b); err != nil {
		b.Skipf("连不上库: %v", err)
	}
	uid := time.Now().UnixNano()
	insert := func(ctx context.Context, n int) {
		for i := range n {
			m := ptable.NewMail()
			m.SetUid(uid)
			m.SetConfId(int32(n))
			m.SetState(int32(i))
			ptable.UserMailTable.Insert(ctx, m)
		}
	}
	b.Cleanup(func() {
		if _, err := active.Load().pool.Exec(context.Background(), `DELETE FROM public.user_mail WHERE uid = $1`, uid); err != nil {
			b.Error(err)
		}
	})
	if err := WithTx(b.Context(), func(ctx context.Context) error { insert(ctx, 100); insert(ctx, 1000); return nil }); err != nil {
		b.Fatal(err)
	}
	errStop := errors.New("stop")
	change := func(ctx context.Context) {
		for _, m := range ptable.UserMailTable.ListByUidConfId(ctx, uid, 100) {
			m.SetState(m.State() + 1)
		}
	}
	for _, bc := range []struct {
		name string
		want error
		fn   func(ctx context.Context)
	}{
		{"读100行", nil, func(ctx context.Context) { ptable.UserMailTable.ListByUidConfId(ctx, uid, 100) }},
		{"读1000行", nil, func(ctx context.Context) { ptable.UserMailTable.ListByUidConfId(ctx, uid, 1000) }},
		{"同一行读100次", nil, func(ctx context.Context) {
			id := ptable.UserMailTable.SelectByUid(ctx, uid).OrderByConfId().First().Id()
			for range 100 {
				ptable.UserMailTable.GetById(ctx, id)
			}
		}},
		{"改100行", nil, change},
		{"改100行再回滚", errStop, change},
		{"插入10行再回滚", errStop, func(ctx context.Context) { insert(ctx, 10) }},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if err := withUID(b.Context(), uid, func(ctx context.Context) error { bc.fn(ctx); return bc.want }); !errors.Is(err, bc.want) {
					b.Fatal(err)
				}
			}
		})
	}
}
