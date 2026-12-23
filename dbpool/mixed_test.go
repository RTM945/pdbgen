package dbpool

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"pdbgen/internal/example/ptable"
)

// 混合的业务请求：BenchmarkMixed 量性能，TestSoak 长时间跑、注入故障、看有没有泄漏和错账。
//
// 资产守恒：每个玩家 mailsPerPlayer 封邮件，所有邮件的 state 加起来等于两个活动的 total 之和。
// 每种写请求都同时改两边，任何一个事务只提交了一半、丢了一次更新、或者重复提交，这个等式就不成立了。

const mailsPerPlayer = 50

var errRejected = errors.New("rejected") // 业务校验没过，事务回滚

type request struct {
	name   string
	weight int // 百分比
	do     func(ctx context.Context, uid int64) error
}

func playerTx(fn func(ctx context.Context, uid int64) error) func(context.Context, int64) error {
	return func(ctx context.Context, uid int64) error {
		return Procedure(ctx, ProcedureOptions{Lock: TryAdvisoryLock(uid)}, func(ctx context.Context) error { return fn(ctx, uid) })
	}
}

func addTotal(ctx context.Context, uid int64, act int32, n int) {
	e := ptable.UserRedEnvelopeTable.GetByUidActId(ctx, uid, act)
	e.SetTotal(e.Total() + int32(n))
}

var requests = []request{
	{"登录", 5, playerTx(func(ctx context.Context, uid int64) error {
		u := ptable.UserTable.GetById(ctx, uid)
		u.SetLastLoginAt(u.LastLoginAt() + 1)
		ptable.UserMailTable.SelectByUid(ctx, uid).OrderByConfId().List()
		ptable.UserRedEnvelopeTable.SelectByUid(ctx, uid).OrderByActId().List()
		return nil
	})},
	{"背包", 20, playerTx(func(ctx context.Context, uid int64) error { // 读全部，改几个：一个道具换到另一个
		mails := ptable.UserMailTable.SelectByUid(ctx, uid).OrderByConfId().List()
		from, to := mails[rand.IntN(len(mails))], mails[rand.IntN(len(mails))]
		from.SetState(from.State() - 1)
		to.SetState(to.State() + 1)
		return nil
	})},
	{"战斗结算", 30, playerTx(func(ctx context.Context, uid int64) error { // 发几种道具，记总数
		mails := ptable.UserMailTable.SelectByUid(ctx, uid).OrderByConfId().Limit(5).List()
		for _, m := range mails {
			m.SetState(m.State() + 1)
		}
		addTotal(ctx, uid, 1, len(mails))
		return nil
	})},
	{"任务领取", 15, playerTx(func(ctx context.Context, uid int64) error { // 删一个旧的，插一个新的
		old := ptable.UserMailTable.SelectByUid(ctx, uid).OrderByConfId().First()
		m := ptable.NewMail()
		m.SetUid(uid)
		m.SetConfId(old.ConfId())
		m.SetState(old.State() + 3)
		old.Delete()
		ptable.UserMailTable.Insert(ctx, m)
		addTotal(ctx, uid, 2, 3)
		return nil
	})},
	{"活动", 10, playerTx(func(ctx context.Context, uid int64) error { // 改了一半发现不行，回滚
		addTotal(ctx, uid, 1, 1)
		if rand.IntN(3) == 0 {
			return errRejected
		}
		m := ptable.UserMailTable.SelectByUid(ctx, uid).OrderByConfId().Desc().First()
		m.SetState(m.State() + 1)
		return nil
	})},
	{"只读", 20, func(ctx context.Context, uid int64) error {
		return Query(ctx, func(ctx context.Context) error {
			ptable.UserMailTable.SelectByUid(ctx, uid).OrderByConfId().Limit(20).List()
			return nil
		})
	}},
}

func pickRequest() request {
	n := rand.IntN(100)
	for _, r := range requests {
		if n -= r.weight; n < 0 {
			return r
		}
	}
	panic("weights must add up to 100")
}

// newPlayers 建 n 个玩家，测试结束时删掉。
func newPlayers(tb testing.TB, n int) []int64 {
	tb.Helper()
	uids := make([]int64, n)
	tb.Cleanup(func() {
		for _, sql := range []string{`DELETE FROM public.user_mail WHERE uid = ANY($1)`, `DELETE FROM public.user_red_envelope WHERE uid = ANY($1)`, `DELETE FROM public."user" WHERE id = ANY($1)`} {
			if _, err := active.Load().pool.Exec(context.Background(), sql, uids); err != nil {
				tb.Error(err)
			}
		}
	})
	if err := WithTx(tb.Context(), func(ctx context.Context) error {
		users := make([]*ptable.User, n)
		for i := range users {
			users[i] = ptable.NewUser()
		}
		ptable.UserTable.InsertAll(ctx, users)
		var mails []*ptable.Mail
		var acts []*ptable.RedEnvelope
		for i, u := range users {
			uids[i] = u.Id()
			mails = append(mails, newMails(u.Id(), mailsPerPlayer)...)
			for act := range int32(2) {
				e := ptable.NewRedEnvelope()
				e.SetUid(u.Id())
				e.SetActId(act + 1)
				acts = append(acts, e)
			}
		}
		ptable.UserMailTable.InsertAll(ctx, mails)
		ptable.UserRedEnvelopeTable.InsertAll(ctx, acts)
		return nil
	}); err != nil {
		tb.Fatal(err)
	}
	return uids
}

// checkPlayers 核对每个玩家的资产守恒。一条语句读完，和正在跑的请求不冲突。
func checkPlayers(tb testing.TB, uids []int64) {
	tb.Helper()
	var wrong int
	if err := active.Load().pool.QueryRow(tb.Context(), `SELECT count(*) FROM unnest($1::bigint[]) AS uid WHERE
		(SELECT count(*) FROM public.user_mail m WHERE m.uid = uid.uid) <> $2 OR
		(SELECT sum(state) FROM public.user_mail m WHERE m.uid = uid.uid) <> (SELECT sum(total) FROM public.user_red_envelope e WHERE e.uid = uid.uid)`,
		uids, mailsPerPlayer).Scan(&wrong); err != nil {
		tb.Fatal(err)
	}
	if wrong != 0 {
		tb.Errorf("%d 个玩家的资产对不上", wrong)
	}
}

// BenchmarkMixed 连库：混合请求的吞吐和延迟分布。热点是八成请求落在 5 个玩家上。
// tx-µs 是一个事务的平均耗时（含等连接），pool-µs 是平均每个请求等连接多久，wal-B/op 是平均每个请求产生的 WAL（整个库的，别的负载也算在内）。
func BenchmarkMixed(b *testing.B) {
	for _, tc := range []struct {
		rtt      time.Duration
		workers  int
		conns    int32
		hotspots bool
	}{
		{0, 1, 50, false}, {0, 16, 50, false}, {0, 64, 50, false}, {0, 128, 50, false},
		{0, 64, 10, false}, {0, 64, 50, true},
		{time.Millisecond, 1, 50, false}, {time.Millisecond, 64, 50, false}, {time.Millisecond, 64, 10, false}, {time.Millisecond, 64, 50, true},
	} {
		b.Run(fmt.Sprintf("rtt=%v/goroutines=%d/conns=%d/热点=%v", tc.rtt, tc.workers, tc.conns, tc.hotspots), func(b *testing.B) {
			openSlow(b, tc.rtt, func(c *Config) { c.MaxConns = tc.conns })
			uids := newPlayers(b, 1000)
			benchMixed(b, tc.workers, func() int64 {
				if tc.hotspots && rand.IntN(10) < 8 {
					return uids[rand.IntN(5)]
				}
				return uids[rand.IntN(len(uids))]
			})
			checkPlayers(b, uids)
		})
	}
}

func benchMixed(b *testing.B, workers int, pick func() int64) {
	wal := func() (n int64) {
		if err := active.Load().pool.QueryRow(context.Background(), `SELECT (pg_current_wal_lsn() - '0/0')::bigint`).Scan(&n); err != nil {
			b.Fatal(err)
		}
		return n
	}
	var mu sync.Mutex
	var costs []time.Duration
	var left, busy, rejected atomic.Int64
	left.Store(int64(b.N))
	walBefore, before := wal(), ReadStats()
	b.ReportAllocs()
	b.ResetTimer()
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			var mine []time.Duration
			for left.Add(-1) >= 0 {
				r, start := pickRequest(), time.Now()
				switch err := r.do(b.Context(), pick()); {
				case err == nil:
					mine = append(mine, time.Since(start))
				case errors.Is(err, ErrAdvisoryLockNotAcquired):
					busy.Add(1)
				case errors.Is(err, errRejected):
					rejected.Add(1)
				default:
					b.Errorf("%s: %v", r.name, err)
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
		if b.N >= 100 {
			b.Error("一次都没有成功")
		}
		return // go test 先用 b.N=1 试跑，那一次可能正好是业务拒绝
	}
	after, n := ReadStats(), float64(b.N)
	slices.Sort(costs)
	for _, p := range []int{500, 950, 990, 999} {
		b.ReportMetric(float64(costs[(len(costs)-1)*p/1000].Microseconds()), fmt.Sprintf("p%d-µs", p))
	}
	procedures := float64(after.ProcedureTime.Count - before.ProcedureTime.Count)
	b.ReportMetric(float64(len(costs))/b.Elapsed().Seconds(), "ok/s")
	b.ReportMetric(float64(busy.Load())*100/n, "busy%")
	b.ReportMetric(float64(rejected.Load())*100/n, "rejected%")
	b.ReportMetric(float64(after.DBCalls-before.DBCalls)/max(procedures, 1), "calls/tx")
	b.ReportMetric(float64(after.Statements-before.Statements)/max(procedures, 1), "stmts/tx")
	b.ReportMetric(float64((after.ProcedureTime.Sum-before.ProcedureTime.Sum).Microseconds())/max(procedures, 1), "tx-µs")
	b.ReportMetric(float64((after.Pool.AcquireDuration()-before.Pool.AcquireDuration()).Microseconds())/n, "pool-µs")
	b.ReportMetric(float64(wal()-walBefore)/n, "wal-B/op")
}

// TestSoak 长跑：混合请求加上故障（提交的结果丢失、连接被杀、调用方取消），每隔一段核对资产、记一行内存、goroutine、
// 连接数，最后看有没有泄漏。平时只跑 2 秒；真正的长跑要自己定时长，并且关掉 go test 的超时：
//
//	PDBGEN_SOAK=24h go test ./dbpool -run TestSoak -timeout 0 -v
func TestSoak(t *testing.T) {
	setupTestDB(t)
	duration := 2 * time.Second
	if s := os.Getenv("PDBGEN_SOAK"); s != "" {
		var err error
		if duration, err = time.ParseDuration(s); err != nil {
			t.Fatal(err)
		}
	}
	const workers = 32
	appName := fmt.Sprintf("pdbgen-soak-%d", time.Now().UnixNano())
	link := openSlow(t, time.Nanosecond, func(c *Config) { c.MaxConns, c.AppName = 16, appName })
	uids := newPlayers(t, 200)
	baseline := runtime.NumGoroutine()

	ctx, stop := context.WithTimeout(t.Context(), duration)
	defer stop()
	var done, busy, rejected, unknown, cancelled, broken atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for ctx.Err() == nil {
				rctx, cancel := context.WithCancel(t.Context())
				if rand.IntN(200) == 0 {
					time.AfterFunc(time.Duration(rand.IntN(2000))*time.Microsecond, cancel)
				}
				r := pickRequest()
				err := r.do(rctx, uids[rand.IntN(len(uids))])
				cancel()
				pgErr, isPg := errors.AsType[*pgconn.PgError](err)
				switch {
				case err == nil:
					done.Add(1)
				case errors.Is(err, ErrAdvisoryLockNotAcquired):
					busy.Add(1)
				case errors.Is(err, errRejected):
					rejected.Add(1)
				case errors.Is(err, ErrCommitUnknown):
					unknown.Add(1)
				case errors.Is(err, context.Canceled):
					cancelled.Add(1)
				case isPg && pgErr.Code == "57P01" || !isPg && isConnError(err):
					broken.Add(1)
				default:
					t.Errorf("%s: 意外的错误: %v", r.name, err)
					stop()
				}
			}
		})
	}
	wg.Go(func() { // 故障：轮流丢一个 COMMIT 的结果、杀一条自己的连接（按 application_name 认）
		for i := 0; ctx.Err() == nil; i++ {
			if i%2 == 0 {
				link.LoseCommits.Add(1)
			} else if _, err := active.Load().pool.Exec(t.Context(), `SELECT pg_terminate_backend(pid) FROM pg_stat_activity
				WHERE application_name = $1 AND pid <> pg_backend_pid() ORDER BY random() LIMIT 1`, appName); err != nil && !isConnError(err) {
				t.Error(err)
			}
			select {
			case <-ctx.Done():
			case <-time.After(100 * time.Millisecond):
			}
		}
	})

	var heaps []uint64
	report := func() {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		heaps = append(heaps, m.HeapAlloc)
		pool := ReadStats().Pool
		t.Logf("成功 %d，忙 %d，业务拒绝 %d，结果未知 %d，取消 %d，连接断开 %d；堆 %.1f MB，goroutine %d，连接 %d（累计新建 %d）",
			done.Load(), busy.Load(), rejected.Load(), unknown.Load(), cancelled.Load(), broken.Load(),
			float64(m.HeapAlloc)/(1<<20), runtime.NumGoroutine(), pool.TotalConns(), pool.NewConnsCount())
	}
	tick := time.NewTicker(min(max(duration/20, 500*time.Millisecond), 10*time.Minute))
	defer tick.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case <-tick.C:
			report()
		}
	}
	wg.Wait()
	link.LoseCommits.Store(0)
	waitIdle(t)
	report()
	checkPlayers(t, uids)

	active.Load().pool.Reset() // 关掉空闲连接，它们的 goroutine 跟着结束
	for deadline := time.Now().Add(5 * time.Second); runtime.NumGoroutine() > baseline+5; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Errorf("goroutine 没有降回来: 开始 %d，现在 %d", baseline, runtime.NumGoroutine())
			break
		}
	}
	if first, last := heaps[0], heaps[len(heaps)-1]; last > 2*first+16<<20 {
		t.Errorf("堆一直在涨: %v", heaps)
	}
	if done.Load() == 0 || duration >= 10*time.Second && (unknown.Load() == 0 || broken.Load() == 0) {
		t.Error("成功、结果未知、连接断开应该都出现过")
	}
}

// isConnError 报告 err 是不是连接断开造成的。
func isConnError(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.Code == "57P01" || errors.Is(err, pgconn.ErrConnClosed) ||
		strings.Contains(err.Error(), "unexpected EOF") || strings.Contains(err.Error(), "connection reset") || strings.Contains(err.Error(), "broken pipe")
}
