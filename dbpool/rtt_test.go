package dbpool

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"pdbgen/internal/example/ptable"
)

// slowLink 是测试用的 TCP 代理：把 PostgreSQL 的回应推迟 rtt 再交给客户端，模拟应用和数据库之间的网络；
// 同时数真实的往返次数，和框架自己数的逻辑交互次数对照。延迟只加在一个方向，因为 time.Sleep 有
// 最多 1ms 的误差，两个方向各睡一次误差就翻倍。实际生效的延迟看 BenchmarkRTT 的 SELECT1。
type slowLink struct {
	rtt   time.Duration
	turns atomic.Int64 // 客户端收到过回应之后又发数据的次数。边发边收的大 Batch 会多数几次
}

type chunk struct {
	at   time.Time
	data []byte
}

func (l *slowLink) pipe(dst, src net.Conn, delay time.Duration, onRead func()) {
	queue := make(chan chunk, 1024)
	go func() {
		defer close(queue)
		for {
			buf := make([]byte, 32<<10)
			n, err := src.Read(buf)
			if n > 0 {
				onRead()
				queue <- chunk{time.Now().Add(delay), buf[:n]}
			}
			if err != nil {
				return
			}
		}
	}()
	for c := range queue {
		if delay >= time.Millisecond {
			time.Sleep(time.Until(c.at))
		}
		for time.Now().Before(c.at) { // 不到 1ms 的延迟 Sleep 睡不准，空转等
			runtime.Gosched()
		}
		if _, err := dst.Write(c.data); err != nil {
			break
		}
	}
	_ = dst.Close()
	_ = src.Close()
	_, _ = io.Copy(io.Discard, src)
	for range queue {
	}
}

// openSlow 把默认句柄换成经过代理的连接，结束时换回来。rtt 是 0 时直连，不经过代理（不数往返次数）。
func openSlow(tb testing.TB, rtt time.Duration, change func(*Config)) *slowLink {
	tb.Helper()
	if testInitErr != nil {
		tb.Skip(testInitErr)
	}
	u, err := url.Parse(testSchema.URL)
	if err != nil {
		tb.Fatal(err)
	}
	target := u.Host
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	l := &slowLink{rtt: rtt}
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", target)
			if err != nil {
				_ = client.Close()
				continue
			}
			var replied atomic.Bool // 两个方向的 goroutine 都访问
			replied.Store(true)
			go l.pipe(server, client, 0, func() {
				if replied.Swap(false) {
					l.turns.Add(1)
				}
			})
			go l.pipe(client, server, l.rtt, func() { replied.Store(true) })
		}
	}()

	cfg := SchemaConfig(testSchema)
	cfg.ShowSQL, cfg.MinConns, cfg.MaxConns = false, 0, 50
	if rtt > 0 {
		u.Host = ln.Addr().String()
		cfg.URL = u.String()
	}
	if change != nil {
		change(&cfg)
	}
	Close()
	if err := Open(context.Background(), cfg); err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		Close()
		_ = ln.Close()
		if err := Init(context.Background(), testSchema); err != nil {
			tb.Error(err)
		}
	})
	return l
}

var errUndo = errors.New("undo") // 场景结束时回滚，不留数据

// rttScene 是一种业务写法，calls 是期望的逻辑交互次数（Stats.DBCalls），包含 BEGIN 和 COMMIT / ROLLBACK。
type rttScene struct {
	name  string
	calls int
	opts  func(uid int64) ProcedureOptions
	want  error
	fn    func(ctx context.Context, uid int64, ids []int64)

	// bigBatch：一个 Batch 大到要边发边收，代理数到的收发轮次（slowLink.turns）可能比 calls 多。逻辑次数照样要对。
	bigBatch bool
}

func noLock(int64) ProcedureOptions       { return ProcedureOptions{} }
func tryLock(uid int64) ProcedureOptions  { return ProcedureOptions{Lock: TryAdvisoryLock(uid)} }
func waitLock(uid int64) ProcedureOptions { return ProcedureOptions{Lock: AdvisoryLock(uid)} }

func newMails(uid int64, n int) []*ptable.Mail {
	mails := make([]*ptable.Mail, n)
	for i := range mails {
		mails[i] = ptable.NewMail()
		mails[i].SetUid(uid)
		mails[i].SetConfId(int32(i + 1000))
	}
	return mails
}

func rttScenes() []rttScene {
	getSet := func(ctx context.Context, _ int64, ids []int64) {
		m := ptable.UserMailTable.GetById(ctx, ids[0])
		m.SetState(m.State() + 1)
	}
	scenes := []rttScene{
		{name: "空事务", calls: 2, opts: noLock, fn: func(context.Context, int64, []int64) {}},
		{name: "持锁空事务", calls: 2, opts: tryLock, fn: func(context.Context, int64, []int64) {}},
		{name: "try锁读改写", calls: 4, opts: tryLock, fn: getSet},
		{name: "阻塞锁读改写", calls: 4, opts: waitLock, fn: getSet},
		{name: "改了再回滚", calls: 3, opts: tryLock, want: errUndo, fn: getSet},
		{name: "同一行读20次", calls: 3, opts: tryLock, fn: func(ctx context.Context, _ int64, ids []int64) {
			for range 20 {
				ptable.UserMailTable.GetById(ctx, ids[0])
			}
		}},
		{name: "改50行", calls: 4, opts: tryLock, fn: func(ctx context.Context, uid int64, _ []int64) {
			for _, m := range ptable.UserMailTable.SelectByUid(ctx, uid).OrderByConfId().List() {
				m.SetState(m.State() + 1)
			}
		}},
	}
	for _, n := range []int{5, 10, 20, 50} {
		scenes = append(scenes, rttScene{name: fmt.Sprintf("逐个读%d行再改", n), calls: 3 + n, opts: tryLock, fn: func(ctx context.Context, _ int64, ids []int64) {
			for _, id := range ids[:n] {
				m := ptable.UserMailTable.GetById(ctx, id)
				m.SetState(m.State() + 1)
			}
		}})
	}
	for _, n := range []int{1, 10, 20, 100} {
		scenes = append(scenes, rttScene{name: fmt.Sprintf("逐条插入%d行", n), calls: 2 + n, opts: tryLock, want: errUndo, fn: func(ctx context.Context, uid int64, _ []int64) {
			for _, m := range newMails(uid, n) {
				ptable.UserMailTable.Insert(ctx, m)
			}
		}})
	}
	for _, n := range []int{5, 10, 20, 50} {
		scenes = append(scenes, rttScene{name: fmt.Sprintf("ListByIds读%d行再改", n), calls: 4, opts: tryLock, fn: func(ctx context.Context, _ int64, ids []int64) {
			for _, m := range ptable.UserMailTable.ListByIds(ctx, ids[:n]) {
				m.SetState(m.State() + 1)
			}
		}})
	}
	for _, n := range []int{1, 10, 20, 100, 1000} {
		scenes = append(scenes, rttScene{name: fmt.Sprintf("InsertAll插入%d行", n), calls: 3, opts: tryLock, want: errUndo, fn: func(ctx context.Context, uid int64, _ []int64) {
			ptable.UserMailTable.InsertAll(ctx, newMails(uid, n))
		}, bigBatch: n >= 100})
	}
	return append(scenes, rttScene{name: "批量插入后再改", calls: 4, opts: tryLock, fn: func(ctx context.Context, uid int64, _ []int64) {
		mails := newMails(uid, 10)
		ptable.UserMailTable.InsertAll(ctx, mails)
		for _, m := range mails {
			m.Delete()
		}
	}})
}

// seedMails 插 50 封邮件，返回主键。
func seedMails(tb testing.TB, uid int64) []int64 {
	tb.Helper()
	var ids []int64
	if err := WithTx(context.Background(), func(ctx context.Context) error {
		for _, m := range newMails(uid, 50) {
			ptable.UserMailTable.Insert(ctx, m)
			ids = append(ids, m.Id())
		}
		return nil
	}); err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		if _, err := active.Load().pool.Exec(context.Background(), `DELETE FROM public.user_mail WHERE uid = $1`, uid); err != nil {
			tb.Error(err)
		}
	})
	return ids
}

func (s rttScene) run(ctx context.Context, uid int64, ids []int64) error {
	err := Procedure(ctx, s.opts(uid), func(ctx context.Context) error { s.fn(ctx, uid, ids); return s.want })
	return checkResult(err, s.want)
}

// checkResult 在事务的结果 err 不是 want 时返回错误；want 是 nil 时必须成功，不是 nil 时必须失败。
func checkResult(err, want error) error {
	if !errors.Is(err, want) {
		return fmt.Errorf("transaction result is %v, want %v", err, want)
	}
	return nil
}

func TestCheckResult(t *testing.T) {
	for _, tc := range []struct {
		err, want error
		ok        bool
	}{
		{nil, nil, true},
		{errors.New("other"), nil, false},
		{errUndo, errUndo, true},
		{fmt.Errorf("wrapped: %w", errUndo), errUndo, true},
		{nil, errUndo, false},
		{errors.New("other"), errUndo, false},
	} {
		if err := checkResult(tc.err, tc.want); (err == nil) != tc.ok {
			t.Errorf("结果 %v，期望 %v：checkResult 返回 %v", tc.err, tc.want, err)
		}
	}
}

// BenchmarkRTT 各种写法在不同网络延迟下的耗时，rt/op 是代理数到的真实往返次数。
func BenchmarkRTT(b *testing.B) {
	for _, rtt := range []time.Duration{0, 200 * time.Microsecond, 500 * time.Microsecond, time.Millisecond, 2 * time.Millisecond, 5 * time.Millisecond} {
		b.Run(fmt.Sprintf("rtt=%v", rtt), func(b *testing.B) {
			link := openSlow(b, rtt, nil)
			uid := time.Now().UnixNano()
			ids := seedMails(b, uid)
			b.Run("SELECT1", func(b *testing.B) { // 实际生效的一次往返
				for b.Loop() {
					if _, err := active.Load().pool.Exec(b.Context(), "SELECT 1"); err != nil {
						b.Fatal(err)
					}
				}
			})
			for _, s := range rttScenes() {
				b.Run(s.name, func(b *testing.B) {
					before := link.turns.Load()
					b.ReportAllocs()
					for b.Loop() {
						if err := s.run(b.Context(), uid, ids); err != nil {
							b.Fatal(err)
						}
					}
					if rtt > 0 {
						b.ReportMetric(float64(link.turns.Load()-before)/float64(b.N), "rt/op")
					}
				})
			}
		})
	}
}
