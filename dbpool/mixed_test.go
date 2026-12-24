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

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"pdbgen/dbctx"
	"pdbgen/internal/example/ptable"
)

// 混合的业务请求：BenchmarkMixed 量性能，TestSoak 长时间跑、注入故障、看有没有泄漏和错账。
//
// 资产守恒：每个玩家 mailsPerPlayer 封邮件、活动 1 和 2 各一条，所有邮件的 state 加起来等于两个活动的 total 之和。
// 每种写请求都同时改两边，所以一个事务只提交了一半、只丢了一边的更新、行少了，都会对不上。
//
// 它发现不了整个请求多做了一遍、或者说成功了其实没做：两边一起变，还是平的。这些由幂等购买的
// TestPurchaseUnderFaults 验证，那里逐个请求和库里的订单比。

const (
	mailsPerPlayer = 50
	readOnly       = "只读" // 唯一不写的请求，走 Query
)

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

// battle 发 5 种道具，记总数。
var battle = playerTx(func(ctx context.Context, uid int64) error {
	mails := ptable.UserMailTable.SelectByUid(ctx, uid).OrderByConfId().Limit(5).List()
	for _, m := range mails {
		m.SetState(m.State() + 1)
	}
	addTotal(ctx, uid, 1, len(mails))
	return nil
})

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
	{"战斗结算", 30, battle},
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
	{readOnly, 20, func(ctx context.Context, uid int64) error {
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

// badPlayers 核对每个玩家的邮件数、活动和资产守恒，返回哪几个玩家哪里不对（最多写 5 个），都对返回空。
// 一条语句读完，看到的是同一个快照，和正在跑的请求不冲突。
func badPlayers(ctx context.Context, uids []int64) (string, error) {
	// 一行都没有时 sum 是 NULL，NULL <> 10 不是 true，所以用 IS DISTINCT FROM
	rows, err := active.Load().pool.Query(ctx, `
		SELECT count(*) OVER (), p.uid, m.n, COALESCE(m.assets, 0), COALESCE(e.acts, '{}'), COALESCE(e.total, 0)
		FROM unnest($1::bigint[]) AS p(uid)
		CROSS JOIN LATERAL (SELECT count(*) AS n, sum(state) AS assets FROM public.user_mail WHERE user_mail.uid = p.uid) m
		CROSS JOIN LATERAL (SELECT array_agg(act_id ORDER BY act_id) AS acts, sum(total) AS total
			FROM public.user_red_envelope WHERE user_red_envelope.uid = p.uid) e
		WHERE m.n <> $2 OR e.acts IS DISTINCT FROM '{1,2}'::int[] OR m.assets IS DISTINCT FROM e.total
		ORDER BY p.uid LIMIT 5`, uids, mailsPerPlayer)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	var bad, uid, mails, assets, total int64
	var acts []int32
	_, err = pgx.ForEachRow(rows, []any{&bad, &uid, &mails, &assets, &acts, &total}, func() error {
		if b.Len() == 0 {
			fmt.Fprintf(&b, "%d 个玩家的资产不对", bad)
		}
		fmt.Fprintf(&b, "\nuid %d: 邮件 %d 封（应该 %d），活动 %v（应该 [1 2]），邮件资产 %d，活动累计 %d，差 %d", uid, mails, mailsPerPlayer, acts, assets, total, assets-total)
		return nil
	})
	return b.String(), err
}

// checkPlayers 核对资产，不对就让测试失败。借到的连接正好被长跑测试杀了时换一条再查。
func checkPlayers(ctx context.Context, tb testing.TB, uids []int64) {
	tb.Helper()
	bad, err := badPlayers(ctx, uids)
	for range 20 {
		if err == nil || !isConnError(err) {
			break
		}
		bad, err = badPlayers(ctx, uids)
	}
	if err != nil {
		tb.Errorf("核对资产: %v", err)
	} else if bad != "" {
		tb.Error(bad)
	}
}

// TestBadPlayers 核对资产的语句自己是对的：少了行、多了行、活动不对、加起来不相等都能发现，并且只报不对的那个玩家。
func TestBadPlayers(t *testing.T) {
	setupTestDB(t)
	const noActs, noMails = `DELETE FROM public.user_red_envelope WHERE uid = $1`, `DELETE FROM public.user_mail WHERE uid = $1`
	for _, tc := range []struct {
		name  string
		empty bool // 不做战斗结算，两边都是 0
		sqls  []string
		want  string // 空的是应该没有问题
	}{
		{"正常", false, nil, ""},
		{"两边都是 0", true, nil, ""},
		{"活动全没了", false, []string{noActs}, "活动 []（应该 [1 2]），邮件资产 5，活动累计 0，差 5"},
		{"活动全没了，邮件资产是 0", true, []string{noActs}, "活动 []（应该 [1 2]），邮件资产 0，活动累计 0，差 0"},
		{"少一个累计是 0 的活动", false, []string{noActs + ` AND act_id = 2`}, "活动 [1]（应该 [1 2]），邮件资产 5，活动累计 5，差 0"},
		{"活动 ID 不对", false, []string{`UPDATE public.user_red_envelope SET act_id = 3 WHERE uid = $1 AND act_id = 2`}, "活动 [1 3]（应该 [1 2]）"},
		{"少一封资产是 0 的邮件", false, []string{noMails + ` AND conf_id = 1049`}, "邮件 49 封（应该 50）"},
		{"多一封邮件", false, []string{`INSERT INTO public.user_mail (uid, conf_id) VALUES ($1, 1)`}, "邮件 51 封（应该 50）"},
		{"邮件全没了，活动累计是 0", true, []string{noMails}, "邮件 0 封（应该 50）"},
		{"都没了", false, []string{noActs, noMails}, "邮件 0 封（应该 50），活动 []"},
		{"加起来不相等", false, []string{`UPDATE public.user_red_envelope SET total = total + 2 WHERE uid = $1 AND act_id = 2`}, "邮件资产 5，活动累计 7，差 -2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uids := newPlayers(t, 3)
			for _, uid := range uids {
				if !tc.empty {
					if err := battle(t.Context(), uid); err != nil {
						t.Fatal(err)
					}
				}
			}
			for _, sql := range tc.sqls {
				if tag, err := active.Load().pool.Exec(t.Context(), sql, uids[1]); err != nil || tag.RowsAffected() == 0 {
					t.Fatalf("%s: 改了 %d 行，%v", sql, tag.RowsAffected(), err)
				}
			}
			got, err := badPlayers(t.Context(), uids)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "" && got != "" || tc.want != "" && (!strings.Contains(got, tc.want) ||
				!strings.HasPrefix(got, fmt.Sprintf("1 个玩家的资产不对\nuid %d: ", uids[1])) || strings.Count(got, "uid ") != 1) {
				t.Errorf("期望 %q，实际 %q", tc.want, got)
			}
		})
	}
}

// BenchmarkMixed 连库：混合请求的吞吐和延迟。热点是八成请求落在 5 个玩家上。次数（b.N）是总共尝试了多少个请求。
//
//	ok、ok-write/s、ok-read/s         成功的请求数，每秒成功的写事务、只读请求
//	busy%、rejected%                  锁忙、业务拒绝占全部请求的比例
//	p50-µs …                          只算成功的请求，一次调用的耗时。锁忙之后玩家还要重试，那部分不在里面
//	hot-p99-µs、other-p99-µs          同上，热点玩家和其他玩家分开。要和同样并发、没有热点的那一项比，才看得出别人受了多大影响
//	calls/proc、stmts/proc、proc-µs    平均每个 Procedure，包括锁忙和被拒绝的（锁忙的只有加锁和回滚两次交互），不含只读请求。
//	                                  热点场景的数字因此偏小，不能当成一个成功事务的往返次数，那个看 TestRoundTrips
//	pool-µs、wal-B/op                 平均每个请求等连接多久、产生多少 WAL（整个库的，别的负载也算在内）
//
// 样本不够、最慢的那部分连一个样本都没有的分位数不输出。
func BenchmarkMixed(b *testing.B) {
	for _, tc := range []struct {
		rtt      time.Duration
		workers  int
		conns    int32
		hotspots int // 热点玩家的个数
	}{
		{0, 1, 50, 0}, {0, 16, 50, 0}, {0, 64, 50, 0}, {0, 128, 50, 0},
		{0, 64, 10, 0}, {0, 64, 50, 5},
		{time.Millisecond, 1, 50, 0}, {time.Millisecond, 64, 50, 0}, {time.Millisecond, 64, 10, 0}, {time.Millisecond, 64, 50, 5},
	} {
		b.Run(fmt.Sprintf("rtt=%v/goroutines=%d/conns=%d/热点=%d", tc.rtt, tc.workers, tc.conns, tc.hotspots), func(b *testing.B) {
			openSlow(b, tc.rtt, func(c *Config) { c.MaxConns = tc.conns })
			uids := newPlayers(b, 1000)
			benchMixed(b, tc.workers, uids, tc.hotspots)
			checkPlayers(b.Context(), b, uids)
		})
	}
}

// benchMixed 的热点玩家是 uids 的前 hotspots 个。
func benchMixed(b *testing.B, workers int, uids []int64, hotspots int) {
	wal := func() (n int64) {
		if err := active.Load().pool.QueryRow(context.Background(), `SELECT (pg_current_wal_lsn() - '0/0')::bigint`).Scan(&n); err != nil {
			b.Fatal(err)
		}
		return n
	}
	var mu sync.Mutex
	var hot, other []time.Duration // 成功的请求
	var left, reads, busy, rejected atomic.Int64
	left.Store(int64(b.N))
	walBefore, before := wal(), ReadStats()
	b.ReportAllocs()
	b.ResetTimer()
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			var mine [2][]time.Duration // 其他玩家、热点玩家
			for left.Add(-1) >= 0 {
				i := rand.IntN(len(uids))
				if hotspots > 0 && rand.IntN(10) < 8 {
					i = rand.IntN(hotspots)
				}
				kind := 0
				if i < hotspots { // 按实际的玩家分，均匀选的那两成也可能选到热点玩家
					kind = 1
				}
				r, start := pickRequest(), time.Now()
				switch err := r.do(b.Context(), uids[i]); {
				case err == nil:
					mine[kind] = append(mine[kind], time.Since(start))
					if r.name == readOnly {
						reads.Add(1)
					}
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
			other, hot = append(other, mine[0]...), append(hot, mine[1]...)
		})
	}
	wg.Wait()
	b.StopTimer()
	all := slices.Concat(hot, other)
	if len(all) == 0 && b.N >= 100 { // go test 先用 b.N=1 试跑，那一次可能正好是业务拒绝
		b.Error("一次都没有成功")
	}
	quantile := func(costs []time.Duration, permille int, unit string) {
		if len(costs)*(1000-permille) < 1000 {
			return
		}
		slices.Sort(costs)
		b.ReportMetric(float64(costs[(len(costs)-1)*permille/1000].Microseconds()), unit)
	}
	quantile(all, 500, "p50-µs")
	quantile(all, 950, "p95-µs")
	quantile(all, 990, "p99-µs")
	quantile(all, 999, "p99.9-µs")
	if hotspots > 0 {
		quantile(hot, 990, "hot-p99-µs")
		quantile(other, 990, "other-p99-µs")
	}
	after, n, seconds := ReadStats(), float64(b.N), b.Elapsed().Seconds()
	b.ReportMetric(float64(len(all)), "ok")
	b.ReportMetric(float64(int64(len(all))-reads.Load())/seconds, "ok-write/s")
	b.ReportMetric(float64(reads.Load())/seconds, "ok-read/s")
	b.ReportMetric(float64(busy.Load())*100/n, "busy%")
	b.ReportMetric(float64(rejected.Load())*100/n, "rejected%")
	if procedures := float64(after.ProcedureTime.Count - before.ProcedureTime.Count); procedures > 0 {
		b.ReportMetric(float64(after.DBCalls-before.DBCalls)/procedures, "calls/proc")
		b.ReportMetric(float64(after.Statements-before.Statements)/procedures, "stmts/proc")
		b.ReportMetric(float64((after.ProcedureTime.Sum-before.ProcedureTime.Sum).Microseconds())/procedures, "proc-µs")
	}
	b.ReportMetric(float64((after.Pool.AcquireDuration()-before.Pool.AcquireDuration()).Microseconds())/n, "pool-µs")
	b.ReportMetric(float64(wal()-walBefore)/n, "wal-B/op")
}

// TestSoak 长跑：混合请求加上故障（提交的结果丢失、连接被杀、调用方取消），每隔一段核对资产、记一行内存、goroutine、
// 连接数，结束后再核对一次。平时只跑 2 秒；真正的长跑要自己定时长：
//
//	PDBGEN_REQUIRE_DB=1 PDBGEN_SOAK=1h go test ./dbpool -run TestSoak -count=1 -timeout 65m -v
//
// -count=1 不能省：同样的命令跑第二遍，go test 会直接给出上次的结果（显示 (cached)），其实没有跑。
// -timeout 比时长多 5 分钟：不写是 10 分钟，长跑会被它打断；写 0 就没有上限了。
//
// 连接没有还回池、goroutine 没有降回来，是确定的泄漏，直接失败。堆只是趋势：每次 GC 之后再量，最后比第一次的两倍
// 还多 16 MB 才失败，涨得更慢的要自己看日志里的那一列。
//
// 出了错马上停。到时间 30 秒之后取消所有请求，正在等数据库的会返回，COMMIT、ROLLBACK 最多再等 CommitTimeout。
// 取消只对理会 ctx 的操作有用：死锁、死循环停不下来，要靠 -timeout 结束整个进程，它会打出所有 goroutine 的栈，
// 但不做清理，库里会留下测试的玩家。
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
	hard, cancelAll := context.WithTimeout(t.Context(), duration+30*time.Second) // 卡住的请求到这时被取消，算意外的错误
	defer cancelAll()
	var done, busy, rejected, unknown, cancelled, broken, killed atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for ctx.Err() == nil {
				rctx, cancel := context.WithCancel(hard)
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
				case errors.Is(err, context.Canceled) && hard.Err() == nil:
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
			} else if sent, err := killConn(hard, active.Load().pool, appName); sent {
				killed.Add(1)
			} else if err != nil && !isConnError(err) { // 借到的连接可能正好是之前杀掉的
				t.Errorf("杀连接: %v", err)
				stop()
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
		t.Logf("成功 %d，忙 %d，业务拒绝 %d，结果未知 %d，取消 %d，连接断开 %d（发出终止信号 %d 次）；堆 %.1f MB，goroutine %d，连接 %d（累计新建 %d）",
			done.Load(), busy.Load(), rejected.Load(), unknown.Load(), cancelled.Load(), broken.Load(), killed.Load(),
			float64(m.HeapAlloc)/(1<<20), runtime.NumGoroutine(), pool.TotalConns(), pool.NewConnsCount())
	}
	tick := time.NewTicker(min(max(duration/20, 500*time.Millisecond), 10*time.Minute))
	defer tick.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case <-tick.C:
			report()
			if checkPlayers(hard, t, uids); t.Failed() {
				stop()
			}
		}
	}
	wg.Wait()
	link.LoseCommits.Store(0)
	waitIdle(t)
	report()
	checkPlayers(t.Context(), t, uids)

	active.Load().pool.Reset() // 关掉空闲连接，它们的 goroutine 跟着结束
	for deadline := time.Now().Add(5 * time.Second); runtime.NumGoroutine() > baseline+5; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Errorf("goroutine 没有降回来: 开始 %d，现在 %d", baseline, runtime.NumGoroutine())
			break
		}
	}
	if first, last := heaps[0], heaps[len(heaps)-1]; last > 2*first+16<<20 {
		t.Errorf("堆比开始时大了很多，可能有泄漏: %v", heaps)
	}
	if done.Load() == 0 || duration >= 10*time.Second && (unknown.Load() == 0 || broken.Load() == 0 || killed.Load() == 0 || cancelled.Load() == 0) {
		t.Errorf("故障没有真的发生: 成功 %d，结果未知 %d，连接断开 %d（发出终止信号 %d 次），取消 %d", done.Load(), unknown.Load(), broken.Load(), killed.Load(), cancelled.Load())
	}
}

// killConn 随机挑一条 application_name 是 appName 的连接（不包括执行这条语句的），让数据库终止它。
// 返回终止信号有没有发出去：没有这样的连接，或者它刚好自己退出了，都是 false。连接真的断了没有，要看用它的请求。
func killConn(ctx context.Context, q dbctx.Querier, appName string) (sent bool, err error) {
	err = q.QueryRow(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity
		WHERE application_name = $1 AND pid <> pg_backend_pid() ORDER BY random() LIMIT 1`, appName).Scan(&sent)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return sent, err
}

// exitedBackend 让 killConn 挑中的连接在收到信号之前就已经退出：换成一个不存在的进程号，数据库返回一行 false。
type exitedBackend struct{ dbctx.Querier }

func (q exitedBackend) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return q.Querier.QueryRow(ctx, strings.Replace(sql, "pg_terminate_backend(pid)", "pg_terminate_backend(2147483647)", 1), args...)
}

// TestKillConn 一次只杀一条指定名字的连接；没有可杀的、信号没发出去都返回 false，不碰别的连接。
func TestKillConn(t *testing.T) {
	setupTestDB(t)
	pool := active.Load().pool
	appName := fmt.Sprintf("pdbgen-kill-%d", time.Now().UnixNano())
	begin := func(name string) pgx.Tx { // 开着事务，经过 pgBouncer 时也各占一个后端
		cfg := pool.Config().ConnConfig
		cfg.RuntimeParams["application_name"] = name
		conn, err := pgx.ConnectConfig(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close(context.Background()) })
		tx, err := conn.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	begin(appName)
	begin(appName)
	other := begin(appName + "-other")

	for _, tc := range []struct {
		name    string
		q       dbctx.Querier
		appName string
		sent    bool
		left    int // 之后还剩几条
	}{
		{"没有这个名字的连接", pool, appName + "-none", false, 2},
		{"挑中的已经退出", exitedBackend{pool}, appName, false, 2},
		{"杀第一条", pool, appName, true, 1},
		{"杀第二条", pool, appName, true, 0},
		{"都杀完了", pool, appName, false, 0},
	} {
		if sent, err := killConn(t.Context(), tc.q, tc.appName); err != nil || sent != tc.sent {
			t.Fatalf("%s: 发出信号 = %v，%v，应该是 %v", tc.name, sent, err, tc.sent)
		}
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) { // 收到信号到退出要一点时间
			var left int
			if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE application_name = $1`, appName).Scan(&left); err != nil {
				t.Fatal(err)
			}
			if left == tc.left {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: 还剩 %d 条连接，应该是 %d", tc.name, left, tc.left)
			}
		}
	}
	if _, err := other.Exec(t.Context(), "SELECT 1"); err != nil {
		t.Errorf("别的连接也断了: %v", err)
	}
}

// isConnError 报告 err 是不是连接断开造成的。
func isConnError(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.Code == "57P01" || errors.Is(err, pgconn.ErrConnClosed) ||
		strings.Contains(err.Error(), "unexpected EOF") || strings.Contains(err.Error(), "connection reset") || strings.Contains(err.Error(), "broken pipe")
}
