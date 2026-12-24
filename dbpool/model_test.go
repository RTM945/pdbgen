package dbpool

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"pdbgen/dbctx"
	"pdbgen/internal/example/ptable"
)

// 实体生命周期的随机测试：随机地插入、改、删、查、从别的连接上改，再提交或者回滚，每一步都和一个简单的参考模型对照。
// 模型只按 design.md 第 2 节的约定记"库里有什么、内存里应该是什么"，不看实现。
// 不包括：COMMIT 结果不确定（TestUnknownCommitEntityLifecycle、TestCommitResponseLost）、改唯一键撞车（TestDeleteThenInsertSameUniqueKeyFails）。

// row 是 user_red_envelope 一行里测试用到的列。
type row struct {
	uid   int64
	act   int32
	today int32
	total int32
}

// entity 是一个实体应该有的样子。
type entity struct {
	ptr *ptable.RedEnvelope
	id  int64 // 0 = 没插入

	read row // 最后一次从库里读到的值；本事务插入的是插入前的值，回滚后恢复成它
	now  row // 内存里现在的值

	inserted bool // 本事务插入的
	deleted  bool
	foreign  bool // 别的玩家的行，只读

	actDirty, todayDirty, totalDirty bool
}

func (e *entity) dirty() bool { return !e.deleted && (e.actDirty || e.todayDirty || e.totalDirty) }

// model 是参考模型。
type model struct {
	t         *testing.T
	r         *rand.Rand
	uid       int64 // 事务持有它的锁
	other     int64 // 另一个玩家
	committed map[int64]row
	fresh     []*entity // 新建了、没插入的（包括插入被回滚的），可以带到下一个事务
	nextAct   int32
	log       []string

	// 当前事务
	table  map[int64]row     // 本事务看到的库：committed 加上本事务插入的
	seen   map[int64]*entity // 登记过的实体
	ending error             // 这一步应该让整个事务以它失败
}

var errModelRollback = errors.New("model rollback")

func (m *model) logf(format string, args ...any) { m.log = append(m.log, fmt.Sprintf(format, args...)) }

func (m *model) errorf(format string, args ...any) {
	m.t.Helper()
	m.t.Fatalf("%s\n操作序列:\n\t%s", fmt.Sprintf(format, args...), strings.Join(m.log, "\n\t"))
}

func (m *model) newAct() int32 { m.nextAct++; return m.nextAct }

// pick 随机选一个 key，没有时 ok 是 false。先排序：map 的顺序每次不同，同一个种子就复现不了。
func pick[V any](r *rand.Rand, from map[int64]V) (id int64, ok bool) {
	if len(from) == 0 {
		return 0, false
	}
	ids := slices.Sorted(maps.Keys(from))
	return ids[r.IntN(len(ids))], true
}

func values(p *ptable.RedEnvelope) row { return row{p.Uid(), p.ActId(), p.TodayCount(), p.Total()} }

func (m *model) newEntity() *entity {
	p := ptable.NewRedEnvelope()
	e := &entity{ptr: p, now: row{uid: m.uid, act: m.newAct(), total: m.r.Int32N(100)}}
	p.SetUid(e.now.uid)
	p.SetActId(e.now.act)
	p.SetTotal(e.now.total)
	return e
}

// misuse 执行一个应该当场 panic 的误用，事务照常继续；want 为空表示应该成功。
func (m *model) misuse(want string, fn func()) {
	m.t.Helper()
	got := ""
	func() {
		defer func() {
			if r := recover(); r != nil {
				if dbctx.AbortError(r) != nil {
					panic(r) // SQL 错误不是误用，交给 Procedure
				}
				got = fmt.Sprint(r)
			}
		}()
		fn()
	}()
	if want == "" && got != "" || !strings.Contains(got, want) {
		m.errorf("期望 panic %q，实际 %q", want, got)
	}
}

// found 是查询读到主键是 id 的行之后应该返回的实体，nil 表示不返回（删除了）。
func (m *model) found(id int64) *entity {
	r := m.table[id]
	e := m.seen[id]
	switch {
	case e == nil:
		e = &entity{id: id, read: r, now: r, foreign: r.uid != m.uid}
		m.seen[id] = e
	case e.deleted:
		return nil
	case e.inserted: // 别人看不到，没人能改
	case e.read != r && e.dirty():
		m.ending = ErrRowChanged
	case e.read != r:
		e.read, e.now = r, r
	}
	return e
}

func (m *model) checkEntity(e *entity, p *ptable.RedEnvelope) {
	m.t.Helper()
	if e.ptr == nil {
		e.ptr = p
	}
	if e.ptr != p {
		m.errorf("id=%d 在事务里有两个对象", e.id)
	}
	if p != nil && (p.Id() != e.id || values(p) != e.now || p.IsDeleted() != e.deleted) {
		m.errorf("内存不对: id=%d %+v deleted=%v，期望 id=%d %+v deleted=%v", p.Id(), values(p), p.IsDeleted(), e.id, e.now, e.deleted)
	}
}

func (m *model) pending(cond func(*entity) bool) bool {
	for _, e := range m.seen {
		if cond(e) {
			return true
		}
	}
	return false
}

// step 随机做一件事。m.ending 不是 nil 时，这件事应该以 panic(abort) 结束整个事务。
func (m *model) step(ctx context.Context) {
	table := ptable.UserRedEnvelopeTable
	const staleQuery = "has unsaved changes to columns used by this query"
	actDirty := func(e *entity) bool { return !e.deleted && e.actDirty }

	switch op := m.r.IntN(16); op {
	case 0, 1: // 插入一个，可能是上次回滚剩下的
		if len(m.fresh) == 0 || m.r.IntN(3) == 0 {
			m.fresh = append(m.fresh, m.newEntity())
		}
		i := m.r.IntN(len(m.fresh))
		e := m.fresh[i]
		m.fresh = slices.Delete(m.fresh, i, i+1)
		m.logf("Insert act=%d", e.now.act)
		table.Insert(ctx, e.ptr)
		m.inserted(e)
	case 2:
		n := m.r.IntN(4)
		batch := append(slices.Clone(m.fresh), m.newEntity(), m.newEntity())[:min(n, len(m.fresh)+2)]
		m.fresh = m.fresh[min(n, len(m.fresh)):]
		m.logf("InsertAll %d 个", len(batch))
		var ptrs []*ptable.RedEnvelope
		for _, e := range batch {
			ptrs = append(ptrs, e.ptr)
		}
		table.InsertAll(ctx, ptrs)
		for _, e := range batch {
			m.inserted(e)
		}
	case 3: // 撞唯一索引：整个事务失败
		id, ok := pick(m.r, m.table)
		if !ok || m.r.IntN(4) > 0 {
			return
		}
		e := m.newEntity()
		e.now.uid, e.now.act = m.table[id].uid, m.table[id].act
		e.ptr.SetUid(e.now.uid)
		e.ptr.SetActId(e.now.act)
		m.logf("Insert 重复的 act=%d", e.now.act)
		m.ending = &pgconn.PgError{Code: "23505"}
		e.inserted, e.read = true, e.now
		m.seen[-1] = e // 主键没有回填，回滚后要恢复成新对象
		table.Insert(ctx, e.ptr)
	case 4, 5, 6, 7: // 改一个登记过的
		id, ok := pick(m.r, m.seen)
		if !ok {
			return
		}
		e, v := m.seen[id], m.r.Int32N(4) // 范围小，常常和原来一样
		want := ""
		switch {
		case e.deleted:
			want = "has been deleted"
		case e.foreign:
			want = "is protected by the lock uid="
		}
		copied := m.r.IntN(8) == 0
		if copied {
			want = "is a copy"
		}
		m.misuse(want, func() {
			p := e.ptr
			if copied {
				c := *p
				p = &c
			}
			switch col := m.r.IntN(5); {
			case col < 2:
				m.logf("id=%d SetTotal(%d) 副本=%v", id, v, copied)
				p.SetTotal(v)
				if want == "" && e.now.total != v {
					e.now.total, e.totalDirty = v, true
				}
			case col < 4:
				m.logf("id=%d SetTodayCount(%d) 副本=%v", id, v, copied)
				p.SetTodayCount(v)
				if want == "" && e.now.today != v {
					e.now.today, e.todayDirty = v, true
				}
			default:
				act := m.newAct()
				m.logf("id=%d SetActId(%d) 副本=%v", id, act, copied)
				p.SetActId(act)
				if want == "" {
					e.now.act, e.actDirty = act, true
				}
			}
		})
		m.checkEntity(e, e.ptr)
	case 8: // 删一个登记过的
		id, ok := pick(m.r, m.seen)
		if !ok {
			return
		}
		e, want := m.seen[id], ""
		if e.foreign {
			want = "is protected by the lock uid="
		}
		m.logf("id=%d Delete", id)
		m.misuse(want, e.ptr.Delete)
		e.deleted = e.deleted || want == ""
	case 9: // GetById：读过的不查库
		id, ok := pick(m.r, m.table)
		if !ok {
			return
		}
		m.logf("GetById(%d)", id)
		e := m.seen[id]
		if e == nil {
			e = m.found(id)
		}
		p := table.GetById(ctx, id)
		if e.deleted {
			if p != nil {
				m.errorf("GetById(%d) 查到了删除的行", id)
			}
			return
		}
		m.checkEntity(e, p)
	case 10: // GetByUidActId：每次查库
		id, ok := pick(m.r, m.table)
		if !ok {
			return
		}
		r := m.table[id]
		m.logf("GetByUidActId(%d, %d)", r.uid, r.act)
		if m.pending(actDirty) {
			m.misuse(staleQuery, func() { table.GetByUidActId(ctx, r.uid, r.act) })
			return
		}
		e := m.found(id)
		p := table.GetByUidActId(ctx, r.uid, r.act)
		if m.ending != nil {
			m.errorf("应该以 %v 结束事务", m.ending)
		}
		if e == nil {
			if p != nil {
				m.errorf("GetByUidActId 查到了删除的行 id=%d", id)
			}
			return
		}
		m.checkEntity(e, p)
	case 11: // ListByIds：读过的不查库，按主键排好序
		var ids, want []int64
		for range m.r.IntN(5) {
			if id, ok := pick(m.r, m.table); ok {
				ids = append(ids, id)
			}
		}
		m.logf("ListByIds(%v)", ids)
		for _, id := range slices.Compact(slices.Sorted(slices.Values(ids))) {
			if m.seen[id] == nil {
				m.found(id)
			}
			if !m.seen[id].deleted {
				want = append(want, id)
			}
		}
		m.checkList(want, table.ListByIds(ctx, ids))
	case 12, 13: // 一个玩家的全部，或者最前面几个
		uid, limit := m.uid, max(0, m.r.IntN(8)-3)
		if m.r.IntN(3) == 0 {
			uid = m.other
		}
		m.logf("SelectByUid(%d) limit=%d", uid, limit)
		query := func() []*ptable.RedEnvelope {
			q := table.SelectByUid(ctx, uid).OrderByActId()
			if limit > 0 {
				return q.Limit(limit).List()
			}
			return q.List()
		}
		if m.pending(actDirty) {
			m.misuse(staleQuery, func() { query() })
			return
		}
		if limit > 0 && m.pending(func(e *entity) bool { return e.deleted }) {
			m.misuse("has an unsaved delete", func() { query() })
			return
		}
		var hits, want []int64
		for id, r := range m.table {
			if r.uid == uid {
				hits = append(hits, id)
			}
		}
		slices.SortFunc(hits, func(a, b int64) int { return int(m.table[a].act - m.table[b].act) })
		if limit > 0 {
			hits = hits[:min(limit, len(hits))]
		}
		for _, id := range hits {
			if m.found(id) != nil {
				want = append(want, id)
			}
			if m.ending != nil { // 读到这一行就失败了，后面的不会再读
				break
			}
		}
		got := query()
		if m.ending != nil {
			m.errorf("应该以 %v 结束事务", m.ending)
		}
		m.checkList(want, got)
	case 14, 15: // 别的连接改、删一行已经提交的，不守锁的约定
		id, ok := pick(m.r, m.seen) // 多数时候挑读过的：读过、被改、再读到，才有东西可测
		if _, exists := m.committed[id]; !ok || !exists || m.r.IntN(4) == 0 {
			if id, ok = pick(m.r, m.committed); !ok {
				return
			}
		}
		if op == 15 && m.r.IntN(3) == 0 {
			m.logf("别的连接删 id=%d", id)
			execOutside(m.t, `DELETE FROM public.user_red_envelope WHERE id = $1`, id)
			delete(m.committed, id)
			delete(m.table, id)
			return
		}
		r := m.committed[id]
		r.total = m.r.Int32N(4)
		m.logf("别的连接改 id=%d total=%d", id, r.total)
		execOutside(m.t, `UPDATE public.user_red_envelope SET total = $2 WHERE id = $1`, id, r.total)
		m.committed[id], m.table[id] = r, r
	}
}

func (m *model) inserted(e *entity) {
	m.t.Helper()
	e.id, e.inserted, e.read = e.ptr.Id(), true, e.now
	if e.id == 0 || m.seen[e.id] != nil {
		m.errorf("插入后的主键不对: %d", e.id)
	}
	m.seen[e.id], m.table[e.id] = e, e.now
	m.checkEntity(e, e.ptr)
}

func (m *model) checkList(want []int64, got []*ptable.RedEnvelope) {
	m.t.Helper()
	if len(got) != len(want) {
		m.errorf("查到 %d 行，期望 %v", len(got), want)
	}
	for i, id := range want {
		m.checkEntity(m.seen[id], got[i])
	}
}

// flushed 是提交后库里应该有的行；有改过、删了的行已经不在库里时返回 ErrRowNotFound。
func (m *model) flushed() (map[int64]row, error) {
	result := maps.Clone(m.table)
	for id, e := range m.seen {
		if !e.deleted && !e.dirty() {
			continue
		}
		r, ok := result[id]
		if !ok {
			return nil, ErrRowNotFound
		}
		if e.deleted {
			delete(result, id)
			continue
		}
		if e.actDirty {
			r.act = e.now.act
		}
		if e.todayDirty {
			r.today = e.now.today
		}
		if e.totalDirty {
			r.total = e.now.total
		}
		result[id] = r
	}
	return result, nil
}

// transaction 跑一个随机的事务，核对结果、库、内存、钩子。
func (m *model) transaction() {
	m.table, m.seen, m.ending = maps.Clone(m.committed), map[int64]*entity{}, nil
	steps, ending := 1+m.r.IntN(12), m.r.IntN(10)
	m.logf("—— BEGIN")

	committedHook, rolledBackHook, panicked := 0, 0, false
	var want error
	var after map[int64]row
	err := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				if r != any(errModelRollback) {
					panic(r)
				}
				panicked, err = true, errModelRollback
			}
		}()
		return withUID(m.t.Context(), m.uid, func(ctx context.Context) error {
			dbctx.AfterCommit(ctx, func(context.Context) { committedHook++ })
			dbctx.AfterRollback(ctx, func(context.Context) { rolledBackHook++ })
			for range steps {
				m.step(ctx)
			}
			switch ending {
			case 0, 1:
				m.logf("返回错误")
				m.ending = errModelRollback
				return errModelRollback
			case 2:
				m.logf("panic")
				m.ending = errModelRollback
				panic(errModelRollback)
			}
			after, want = m.flushed()
			return nil
		})
	}()
	if m.ending != nil {
		want = m.ending
	}
	m.logf("—— 结果 %v", err)

	ok := errors.Is(err, want)
	if pgWant, isPg := errors.AsType[*pgconn.PgError](want); isPg {
		pgGot, isPgGot := errors.AsType[*pgconn.PgError](err)
		ok = isPgGot && pgGot.Code == pgWant.Code
	}
	if !ok || (want == nil) != (err == nil) || panicked != (ending == 2 && m.ending == errModelRollback) {
		m.errorf("期望事务结果是 %v，实际 %v", want, err)
	}
	if want == nil && (committedHook != 1 || rolledBackHook != 0) || want != nil && (committedHook != 0 || rolledBackHook != 1) {
		m.errorf("钩子不对: AfterCommit %d 次，AfterRollback %d 次", committedHook, rolledBackHook)
	}
	if want == nil {
		m.committed = after
	}
	m.checkEnded(want == nil)
	m.checkDatabase()
}

// checkEnded 核对事务结束后的内存：提交的保留改后的值，回滚的恢复；都不能再改。
func (m *model) checkEnded(committed bool) {
	for _, id := range slices.Sorted(maps.Keys(m.seen)) {
		e := m.seen[id]
		if e.ptr == nil { // 在返回之前事务就失败了
			continue
		}
		if !committed {
			e.now, e.deleted = e.read, false
			e.actDirty, e.todayDirty, e.totalDirty = false, false, false
			if e.inserted {
				e.id, e.inserted = 0, false
				m.checkEntity(e, e.ptr)
				if e.now.uid == m.uid && !m.actTaken(e.now.act) {
					m.fresh = append(m.fresh, e) // 能在后面的事务里再插入
				}
				continue
			}
		}
		m.checkEntity(e, e.ptr)
		want := "is not in a transaction"
		if e.deleted {
			want = "has been deleted"
		}
		m.misuse(want, func() { e.ptr.SetTotal(e.now.total + 1) })
		m.checkEntity(e, e.ptr)
	}
}

func (m *model) actTaken(act int32) bool {
	for _, r := range m.committed {
		if r.act == act {
			return true
		}
	}
	return slices.ContainsFunc(m.fresh, func(e *entity) bool { return e.now.act == act })
}

func (m *model) checkDatabase() {
	m.t.Helper()
	rows, err := active.Load().pool.Query(m.t.Context(), `SELECT id, uid, act_id, today_count, total FROM public.user_red_envelope WHERE uid IN ($1, $2)`, m.uid, m.other)
	if err != nil {
		m.t.Fatal(err)
	}
	defer rows.Close()
	got := map[int64]row{}
	for rows.Next() {
		var id int64
		var r row
		if err := rows.Scan(&id, &r.uid, &r.act, &r.today, &r.total); err != nil {
			m.t.Fatal(err)
		}
		got[id] = r
	}
	if err := rows.Err(); err != nil {
		m.t.Fatal(err)
	}
	if len(got) != len(m.committed) {
		m.errorf("库里 %v，期望 %v", got, m.committed)
	}
	for id, r := range m.committed {
		if got[id] != r {
			m.errorf("库里 id=%d 是 %+v，期望 %+v", id, got[id], r)
		}
	}
}

func runModel(t *testing.T, seed uint64) {
	uid := time.Now().UnixNano()
	m := &model{t: t, r: rand.New(rand.NewPCG(seed, 0)), uid: uid, other: uid + 1, committed: map[int64]row{}}
	defer cleanupRedEnvelope(t, context.Background(), m.uid)
	defer cleanupRedEnvelope(t, context.Background(), m.other)
	if err := WithTx(t.Context(), func(ctx context.Context) error {
		for i := range 4 {
			e := m.newEntity()
			if i >= 2 {
				e.now.uid = m.other
				e.ptr.SetUid(m.other)
			}
			ptable.UserRedEnvelopeTable.Insert(ctx, e.ptr)
			m.committed[e.ptr.Id()] = e.now
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for range 8 {
		m.transaction()
	}
}

// TestEntityModel 平时跑固定的 60 个种子（480 个事务）。失败时输出种子和完整的操作序列。
//
//	PDBGEN_MODEL_SEED=17 go test ./dbpool -run TestEntityModel -count=1    只跑一个种子，复现失败
//	PDBGEN_MODEL_TIME=60s go test ./dbpool -run TestEntityModel -count=1   用没跑过的种子一直跑这么久
func TestEntityModel(t *testing.T) {
	reopen(t, func(c *Config) { c.ShowSQL = false })
	run := func(seed uint64) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { runModel(t, seed) })
	}
	if s := os.Getenv("PDBGEN_MODEL_SEED"); s != "" {
		seed, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		run(seed)
		return
	}
	if s := os.Getenv("PDBGEN_MODEL_TIME"); s != "" {
		d, err := time.ParseDuration(s)
		if err != nil {
			t.Fatal(err)
		}
		for end := time.Now().Add(d); time.Now().Before(end) && !t.Failed(); {
			run(rand.Uint64())
		}
		return
	}
	for seed := range uint64(60) {
		run(seed)
	}
}
