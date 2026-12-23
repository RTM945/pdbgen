package dbpool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"pdbgen/dbctx"
	"pdbgen/internal/example/ptable"
)

// BEGIN、SET LOCAL 和拿锁合并成一次往返（DB.begin）。

// TestRoundTrips 每种写法的往返次数：框架数的（Stats.DBCalls）和代理在网络上数到的都要对。
func TestRoundTrips(t *testing.T) {
	link := openSlow(t, time.Nanosecond, nil)
	uid := time.Now().UnixNano()
	ids := seedMails(t, uid)
	for _, s := range rttScenes() {
		calls, turns := ReadStats().DBCalls, link.Turns.Load()
		if err := s.run(t.Context(), uid, ids); err != nil {
			t.Errorf("%s: %v", s.name, err)
		}
		if got := ReadStats().DBCalls - calls; got != uint64(s.calls) {
			t.Errorf("%s: 期望 %d 次交互，实际 %d", s.name, s.calls, got)
		}
		if got := link.Turns.Load() - turns; got < int64(s.calls) || got > int64(s.calls) && !s.bigBatch {
			t.Errorf("%s: 期望 %d 次往返，网络上实际 %d", s.name, s.calls, got)
		}
	}
}

func countMails(t *testing.T, where string, args ...any) (n int) {
	t.Helper()
	if err := active.Load().pool.QueryRow(t.Context(), `SELECT count(*) FROM public.user_mail WHERE `+where, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// waitIdle 等所有连接还回池。断掉的连接由 pgxpool 在后台清理，要等一会儿。
func waitIdle(t *testing.T) {
	t.Helper()
	pool := active.Load().pool
	for deadline := time.Now().Add(5 * time.Second); pool.Stat().AcquiredConns() != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("连接没有还回池，占着 %d 条", pool.Stat().AcquiredConns())
		}
	}
}

// TestLockHeldUntilEnd 四种锁、key 的边界值：进回调时确实持有锁，SET LOCAL 已经生效，事务结束就放开。
func TestLockHeldUntilEnd(t *testing.T) {
	reopen(t, func(c *Config) { c.MaxConns, c.MinConns, c.StatementTimeout = 1, 0, 4321*time.Millisecond })
	locks := map[string]LockSpec{}
	for _, k := range []int64{0, 1, -1, math.MinInt64, math.MaxInt64} {
		locks[fmt.Sprint("try ", k)], locks[fmt.Sprint("wait ", k)] = TryAdvisoryLock(k), AdvisoryLock(k)
	}
	for _, k := range []int32{0, -1, math.MinInt32, math.MaxInt32} {
		locks[fmt.Sprint("try2 ", k)], locks[fmt.Sprint("wait2 ", k)] = TryAdvisoryLock2(k, ^k), AdvisoryLock2(k, ^k)
	}
	const held = `SELECT count(*), coalesce(max(classid::bigint), 0), coalesce(max(objid::bigint), 0), coalesce(max(objsubid), 0)
		FROM pg_locks WHERE locktype = 'advisory' AND granted AND pid = pg_backend_pid()`
	for name, lock := range locks {
		if err := Procedure(t.Context(), ProcedureOptions{Lock: lock}, func(ctx context.Context) error {
			tx := dbctx.SQLTxFromCtx(ctx, ptable.DBName)
			var n, hi, lo, sub int64
			if err := tx.QueryRow(ctx, held).Scan(&n, &hi, &lo, &sub); err != nil {
				return err
			}
			var wantHi, wantLo, wantSub int64
			if key, ok := lock.bigint(); ok {
				wantHi, wantLo, wantSub = int64(uint64(key)>>32), int64(uint32(key)), 1
			} else {
				wantHi, wantLo, wantSub = int64(uint32(lock.args[0].(int32))), int64(uint32(lock.args[1].(int32))), 2
			}
			if n != 1 || hi != wantHi || lo != wantLo || sub != wantSub {
				t.Errorf("%s: 持有的锁不对：%d 把，(%d, %d, %d)，期望 (%d, %d, %d)", name, n, hi, lo, sub, wantHi, wantLo, wantSub)
			}
			var timeout string
			if err := tx.QueryRow(ctx, "SHOW statement_timeout").Scan(&timeout); err != nil || timeout != "4321ms" {
				t.Errorf("%s: SET LOCAL 没有生效：%q %v", name, timeout, err)
			}
			return nil
		}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// 只有一条连接：刚才的锁和 SET LOCAL 都不能留在上面
	var n int
	var timeout string
	pool := active.Load().pool
	if err := errors.Join(pool.QueryRow(t.Context(), "SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND pid = pg_backend_pid()").Scan(&n),
		pool.QueryRow(t.Context(), "SHOW statement_timeout").Scan(&timeout)); err != nil || n != 0 || timeout == "4321ms" {
		t.Errorf("事务结束后连接上还有 %d 把锁，statement_timeout=%s，%v", n, timeout, err)
	}
}

// TestBeginFailures 拿锁那一步的每种失败：回调不执行，错误分类对，连接池只有一条连接也接着能用。
//
// newConns 是失败 3 次、再成功 1 次，池一共新开了几条连接。数的是池到服务端（或 pgBouncer）的连接，不看 pg_backend_pid：
// 经过 pgBouncer 时每个事务都可能换一个后端，和池丢没丢连接无关。必须保证的是：忙和服务端超时是常事，不能丢连接（0）；
// 断了的连接不能再给下一个请求用（3）。客户端取消时也是 3，因为 pgx 5.11 会关掉那条连接，升级 pgx 后不一样了可以改。
func TestBeginFailures(t *testing.T) {
	setupTestDB(t)
	key := time.Now().UnixNano()
	cfg := SchemaConfig(testSchema)
	cfg.IdleInTransactionSessionTimeout, cfg.TransactionTimeout = 0, 0 // 一直占着锁到测试结束，慢机器上会超过 5 秒
	holder, err := New(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	release, done := make(chan struct{}), make(chan struct{})
	ready := make(chan struct{})
	go func() {
		defer close(done)
		if err := holder.Procedure(context.Background(), ProcedureOptions{Lock: AdvisoryLock(key)}, func(context.Context) error {
			close(ready)
			<-release
			return nil
		}); err != nil {
			t.Error(err)
		}
	}()
	<-ready
	defer func() { close(release); <-done }()

	const wait = 150 * time.Millisecond
	pgCode := func(code string) func(error) bool {
		return func(err error) bool {
			pgErr, ok := errors.AsType[*pgconn.PgError](err)
			return ok && pgErr.Code == code
		}
	}
	// 确认在排队了才杀。这把锁的 key 只有这个测试用，排队的只能是它自己开的连接
	kill := func(ctx context.Context, _ context.CancelFunc) error {
		pid, err := waitBlocked(ctx, holder.pool, key)
		if err != nil {
			return err
		}
		var ok bool
		if err := holder.pool.QueryRow(ctx, "SELECT pg_terminate_backend($1)", pid).Scan(&ok); err != nil || !ok {
			return fmt.Errorf("terminate backend %d: ok=%v, err=%v", pid, ok, err)
		}
		return nil
	}
	is := func(target error) func(error) bool { return func(err error) bool { return errors.Is(err, target) } }
	for _, tc := range []struct {
		name string
		lock LockSpec
		conf func(*Config)
		opts func(context.Context) (context.Context, time.Duration)
		side func(context.Context, context.CancelFunc) error // 等锁的同时在另一个 goroutine 里做的事
		want func(error) bool

		newConns int64
	}{
		{name: "try 锁忙", lock: TryAdvisoryLock(key), want: is(ErrAdvisoryLockNotAcquired)},
		{name: "lock_timeout", lock: AdvisoryLock(key), conf: func(c *Config) { c.LockTimeout = wait }, want: is(ErrAdvisoryLockNotAcquired)},
		{name: "statement_timeout", lock: AdvisoryLock(key), conf: func(c *Config) { c.StatementTimeout = wait }, want: pgCode("57014")},
		{name: "预算到期", lock: AdvisoryLock(key), opts: func(ctx context.Context) (context.Context, time.Duration) { return ctx, wait }, want: is(ErrTimeout), newConns: 3},
		{name: "调用方取消", lock: AdvisoryLock(key), side: func(ctx context.Context, cancel context.CancelFunc) error {
			_, err := waitBlocked(ctx, holder.pool, key) // 确认在排队了才取消
			cancel()
			return err
		}, want: is(context.Canceled), newConns: 3},
		{name: "连接被杀", lock: AdvisoryLock(key), side: kill, want: pgCode("57P01"), newConns: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reopen(t, func(c *Config) {
				c.MaxConns, c.MinConns, c.LockTimeout, c.StatementTimeout = 1, 0, 0, 0
				if tc.conf != nil {
					tc.conf(c)
				}
			})
			ok := func(ctx context.Context) error {
				_, err := dbctx.SQLTxFromCtx(ctx, ptable.DBName).Exec(ctx, "SELECT 1")
				return err
			}
			if err := WithTx(t.Context(), ok); err != nil { // 先开好那条连接
				t.Fatal(err)
			}
			pool := active.Load().pool
			before := pool.Stat().NewConnsCount()
			for range 3 {
				ctx, timeout := t.Context(), time.Duration(0)
				if tc.opts != nil {
					ctx, timeout = tc.opts(ctx)
				}
				ctx, cancel := context.WithCancel(ctx)
				var side sync.WaitGroup
				var sideErr error
				if tc.side != nil {
					side.Go(func() {
						if sideErr = tc.side(ctx, cancel); sideErr != nil {
							cancel() // 没做成，不要让下面一直等锁
						}
					})
				}
				err := Procedure(ctx, ProcedureOptions{Lock: tc.lock, Timeout: timeout}, func(context.Context) error {
					t.Error("没拿到锁不应该进回调")
					return nil
				})
				side.Wait()
				cancel()
				if sideErr != nil {
					t.Fatalf("%v（事务返回 %v）", sideErr, err)
				}
				if !tc.want(err) {
					t.Fatalf("错误不对: %v", err)
				}
				waitIdle(t)
			}
			if err := WithTx(t.Context(), ok); err != nil {
				t.Fatalf("之后连接池应该还能用: %v", err)
			}
			if n := pool.Stat().NewConnsCount() - before; n != tc.newConns {
				t.Errorf("新开了 %d 条连接，期望 %d", n, tc.newConns)
			}
			waitIdle(t)
		})
	}
}

// TestLockWaitSeesLatest 等锁等到了之后，回调里读到的是前一个持有者提交的值，不是 BEGIN 时的。
func TestLockWaitSeesLatest(t *testing.T) {
	setupTestDB(t)
	uid := time.Now().UnixNano()
	ids := seedMails(t, uid)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if err := withUID(t.Context(), uid, func(ctx context.Context) error {
				m := ptable.UserMailTable.ListByIds(ctx, ids[:1])[0]
				m.SetState(m.State() + 1)
				return nil
			}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if countMails(t, "id = $1 AND state = 20", ids[0]) != 1 {
		t.Error("20 次加一有丢失")
	}
}

// TestPoolExhausted 连接都被占着时，等到预算到期返回 ErrTimeout，不进回调；连接还回来之后照常能用。
func TestPoolExhausted(t *testing.T) {
	reopen(t, func(c *Config) { c.MaxConns, c.MinConns = 1, 0 })
	if err := WithTx(t.Context(), func(context.Context) error { // 占着唯一的连接
		err := Procedure(t.Context(), ProcedureOptions{Timeout: 50 * time.Millisecond}, func(context.Context) error {
			t.Error("没有连接不应该进回调")
			return nil
		})
		if !errors.Is(err, ErrTimeout) {
			t.Errorf("期望 ErrTimeout，实际 %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := WithTx(t.Context(), func(context.Context) error { return nil }); err != nil {
		t.Error(err)
	}
	waitIdle(t)
}

// TestPoolSizes 连接比 goroutine 少得多时：不泄漏、不串连接，钩子里能开新事务（钩子不占着原来的连接）。
func TestPoolSizes(t *testing.T) {
	setupTestDB(t)
	uid := time.Now().UnixNano()
	boom := errors.New("boom")
	for _, size := range []int32{1, 2, 10} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			reopen(t, func(c *Config) { c.MaxConns, c.MinConns, c.ShowSQL = size, 0, false })
			var wg sync.WaitGroup
			for g := range 32 {
				wg.Go(func() {
					for i := range 8 {
						hook := false
						err := Procedure(t.Context(), ProcedureOptions{Lock: TryAdvisoryLock(uid + int64(g*8+i))}, func(ctx context.Context) error {
							nested := func(ctx context.Context) {
								hook = true
								if err := WithTx(ctx, func(context.Context) error { return nil }); err != nil {
									t.Errorf("钩子里开事务: %v", err)
								}
							}
							dbctx.AfterCommit(ctx, nested)
							dbctx.AfterRollback(ctx, nested)
							switch i % 4 {
							case 1:
								return boom
							case 2:
								_, err := dbctx.SQLTxFromCtx(ctx, ptable.DBName).Exec(ctx, "SELECT 1/0")
								return err
							case 3: // 没读完的结果：连接不能再用，要关掉
								_, err := dbctx.SQLTxFromCtx(ctx, ptable.DBName).Query(ctx, "SELECT generate_series(1, 100000)")
								return errors.Join(err, boom)
							}
							return nil
						})
						if (err == nil) != (i%4 == 0) || !hook {
							t.Errorf("第 %d 种: err=%v，钩子执行了 %v", i%4, err, hook)
						}
					}
				})
			}
			wg.Wait()
			waitIdle(t)
		})
	}
}

// TestEndedTxPanics 留着 SQLTxFromCtx 的结果到事务结束后用：连接已经是别的请求的，必须当场失败。
func TestEndedTxPanics(t *testing.T) {
	setupTestDB(t)
	var tx dbctx.SQLTx
	if err := WithTx(t.Context(), func(ctx context.Context) error { tx = dbctx.SQLTxFromCtx(ctx, ptable.DBName); return nil }); err != nil {
		t.Fatal(err)
	}
	mustPanic(t, "the transaction has ended", func() { _, _ = tx.Exec(t.Context(), "SELECT 1") })
}

// TestSlowProcedureLog 每条语句都不慢、次数太多的 Procedure 和 Query 各记一条，带交互次数，不带参数。
func TestSlowProcedureLog(t *testing.T) {
	setupTestDB(t)
	uid := time.Now().UnixNano()
	ids := seedMails(t, uid)
	reopen(t, func(c *Config) { c.ShowSQL, c.SlowSQL = false, 50*time.Millisecond })
	var buf bytes.Buffer
	SetLogger(slog.New(slog.NewTextHandler(&buf, nil)))
	defer SetLogger(nil)

	loop := func(ctx context.Context) error {
		for _, id := range ids[:30] {
			ptable.UserMailTable.GetById(ctx, id)
			time.Sleep(2 * time.Millisecond)
		}
		return nil
	}
	if err := errors.Join(withUID(t.Context(), uid, loop), Query(t.Context(), loop), withUID(t.Context(), uid, func(context.Context) error { return nil })); err != nil {
		t.Fatal(err)
	}
	log := buf.String()
	for _, want := range []string{`msg="slow procedure"`, "calls=32 statements=30", `msg="slow query callback"`, "calls=30 statements=30"} {
		if strings.Count(log, want) != 1 {
			t.Errorf("日志里应该有一条 %s:\n%s", want, log)
		}
	}
	if strings.Contains(log, fmt.Sprint(uid)) {
		t.Errorf("日志里不能有参数:\n%s", log)
	}
}
