package dbpool

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"pdbgen/internal/example/ptable"
)

// seedMailsWithConfId 给 uid 插入几封邮件，conf_id 依次是 confIds，返回各自的 id（插入顺序，id 递增）。
func seedMailsWithConfId(t *testing.T, ctx context.Context, uid int64, confIds ...int32) []int64 {
	t.Helper()
	var ids []int64
	if err := Procedure(ctx, ProcedureOptions{Lock: AdvisoryLock(uid)}, func(ctx context.Context) error {
		for _, c := range confIds {
			m := ptable.NewMail()
			m.SetUid(uid)
			m.SetConfId(c)
			ptable.UserMailTable.Insert(ctx, m)
			ids = append(ids, m.Id())
		}
		return nil
	}); err != nil {
		t.Fatalf("准备数据失败: %v", err)
	}
	return ids
}

func mailIds(ms []*ptable.Mail) []int64 {
	ids := make([]int64, len(ms))
	for i, m := range ms {
		ids[i] = m.Id()
	}
	return ids
}

// TestSelectByUid 生成的 Select 链在真实 PG 上：开区间、闭区间、上下界同时给都对；排序列相同值时按 id 排，
// Desc 时整体倒过来；行数不超过 LIMIT；First 取第一行、查不到是 nil；按主键排序的 Select 同样。
func TestSelectByUid(t *testing.T) {
	setupTestDB(t)

	ctx := t.Context()
	uid := time.Now().UnixNano() + 300
	defer cleanupMail(t, ctx, uid)
	// conf_id: 1   2   2   3   5（两封 2 用来看相同值时的顺序）
	ids := seedMailsWithConfId(t, ctx, uid, 1, 2, 2, 3, 5)
	c1, c2a, c2b, c3, c5 := ids[0], ids[1], ids[2], ids[3], ids[4]
	sel := func(ctx context.Context) ptable.MailSelectByUid { return ptable.UserMailTable.SelectByUid(ctx, uid) }

	for _, tc := range []struct {
		name  string
		query func(ctx context.Context) []*ptable.Mail
		want  []int64
	}{
		{"不加条件", func(ctx context.Context) []*ptable.Mail { return sel(ctx).OrderByConfId().List() }, []int64{c1, c2a, c2b, c3, c5}},
		{"> 开区间", func(ctx context.Context) []*ptable.Mail { return sel(ctx).WhereConfId(">", 2).OrderByConfId().List() }, []int64{c3, c5}},
		{">= 闭区间", func(ctx context.Context) []*ptable.Mail { return sel(ctx).WhereConfId(">=", 2).OrderByConfId().List() }, []int64{c2a, c2b, c3, c5}},
		{"< 开区间", func(ctx context.Context) []*ptable.Mail { return sel(ctx).WhereConfId("<", 2).OrderByConfId().List() }, []int64{c1}},
		{"<= 闭区间", func(ctx context.Context) []*ptable.Mail { return sel(ctx).WhereConfId("<=", 2).OrderByConfId().List() }, []int64{c1, c2a, c2b}},
		{"[2, 5)", func(ctx context.Context) []*ptable.Mail {
			return sel(ctx).WhereConfId(">=", 2).AndConfId("<", 5).OrderByConfId().List()
		}, []int64{c2a, c2b, c3}},
		{"上界写在前面", func(ctx context.Context) []*ptable.Mail {
			return sel(ctx).WhereConfId("<=", 3).AndConfId(">", 1).OrderByConfId().List()
		}, []int64{c2a, c2b, c3}},
		{"空区间", func(ctx context.Context) []*ptable.Mail {
			return sel(ctx).WhereConfId(">", 3).AndConfId("<", 5).OrderByConfId().List()
		}, nil},
		{"LIMIT", func(ctx context.Context) []*ptable.Mail { return sel(ctx).OrderByConfId().Limit(3).List() }, []int64{c1, c2a, c2b}},
		{"DESC 相同值按 id 倒序", func(ctx context.Context) []*ptable.Mail {
			return sel(ctx).WhereConfId(">=", 2).OrderByConfId().Desc().List()
		}, []int64{c5, c3, c2b, c2a}},
		{"最新的两封", func(ctx context.Context) []*ptable.Mail { return sel(ctx).OrderByConfId().Desc().Limit(2).List() }, []int64{c5, c3}},
		{"条件加 LIMIT", func(ctx context.Context) []*ptable.Mail {
			return sel(ctx).WhereConfId(">", 1).OrderByConfId().Limit(2).List()
		}, []int64{c2a, c2b}},
		{"按主键", func(ctx context.Context) []*ptable.Mail {
			return ptable.UserMailTable.Select(ctx).WhereId(">", c1).AndId("<=", c5).OrderById().Desc().Limit(3).List()
		}, []int64{c5, c3, c2b}},
		{"First", func(ctx context.Context) []*ptable.Mail {
			return []*ptable.Mail{sel(ctx).WhereConfId(">", 1).OrderByConfId().Desc().First()}
		}, []int64{c5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []int64
			if err := Query(ctx, func(ctx context.Context) error {
				got = mailIds(tc.query(ctx))
				return nil
			}); err != nil {
				t.Fatalf("Query: %v", err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("期望 %v，实际 %v", tc.want, got)
			}
		})
	}

	if err := Query(ctx, func(ctx context.Context) error {
		if m := sel(ctx).WhereConfId(">", 5).OrderByConfId().First(); m != nil {
			t.Errorf("查不到时 First 应该返回 nil，实际 id=%d", m.Id())
		}
		return nil
	}); err != nil {
		t.Fatalf("Query: %v", err)
	}
}

// TestSelectInTransaction 在事务里：查出来的行能改、会落库；改了等值列或排序列、还没落库再查 panic（CheckPredicate）；
// 带 Limit / First 时本事务有还没落库的删除也 panic（CheckNoPendingDelete），不带照常查、滤掉删除的行。
func TestSelectInTransaction(t *testing.T) {
	setupTestDB(t)

	ctx := t.Context()
	uid := time.Now().UnixNano() + 400
	defer cleanupMail(t, ctx, uid)
	ids := seedMailsWithConfId(t, ctx, uid, 1, 2, 3)
	lock := ProcedureOptions{Lock: AdvisoryLock(uid)}

	if err := Procedure(ctx, lock, func(ctx context.Context) error {
		ms := ptable.UserMailTable.SelectByUid(ctx, uid).WhereConfId(">=", 2).OrderByConfId().List()
		if len(ms) != 2 {
			t.Fatalf("期望 2 封，实际 %d", len(ms))
		}
		ms[0].SetState(7)
		return nil
	}); err != nil {
		t.Fatalf("事务失败: %v", err)
	}
	if got := mailState(t, ctx, ids[1]); got != 7 {
		t.Fatalf("事务里查出来的行改了应该落库，实际 state=%d", got)
	}

	rollback := errors.New("rollback")
	for _, change := range []struct {
		name string
		set  func(m *ptable.Mail)
	}{
		{"排序列", func(m *ptable.Mail) { m.SetConfId(9) }},
		{"等值列", func(m *ptable.Mail) { m.SetUid(uid + 1) }},
	} {
		msg := catchPanic(t, func() {
			_ = Procedure(ctx, lock, func(ctx context.Context) error {
				ms := ptable.UserMailTable.SelectByUid(ctx, uid).OrderByConfId().List()
				change.set(ms[0])
				ptable.UserMailTable.SelectByUid(ctx, uid).OrderByConfId().List()
				return rollback
			})
		})
		if !strings.Contains(msg, "has unsaved changes to columns used by this query") {
			t.Fatalf("改了%s再查应该 panic，实际: %q", change.name, msg)
		}
	}

	for _, limited := range []struct {
		name  string
		query func(ctx context.Context)
	}{
		{"Limit", func(ctx context.Context) { ptable.UserMailTable.SelectByUid(ctx, uid).OrderByConfId().Limit(2).List() }},
		{"First", func(ctx context.Context) { ptable.UserMailTable.SelectByUid(ctx, uid).OrderByConfId().First() }},
	} {
		msg := catchPanic(t, func() {
			_ = Procedure(ctx, lock, func(ctx context.Context) error {
				ptable.UserMailTable.DeleteById(ctx, ids[0])
				if ms := ptable.UserMailTable.SelectByUid(ctx, uid).OrderByConfId().List(); len(ms) != 2 {
					t.Errorf("不带 LIMIT 时应该照常查、滤掉删除的行，期望 2 封，实际 %d", len(ms))
				}
				limited.query(ctx)
				return rollback
			})
		})
		if !strings.Contains(msg, "has an unsaved delete") {
			t.Fatalf("有待删除的行时 %s 应该 panic，实际: %q", limited.name, msg)
		}
	}
	if got := mailState(t, ctx, ids[0]); got != 0 {
		t.Fatalf("panic 之后删除不应该落库，实际 state=%d", got)
	}
}

// TestSelectQueryRowsAreReadOnly 在 dbpool.Query 里查出来的行只读（脱离事务），和别的查询一样。
func TestSelectQueryRowsAreReadOnly(t *testing.T) {
	setupTestDB(t)

	ctx := t.Context()
	uid := time.Now().UnixNano() + 500
	defer cleanupMail(t, ctx, uid)
	seedMailsWithConfId(t, ctx, uid, 1)

	var m *ptable.Mail
	if err := Query(ctx, func(ctx context.Context) error {
		m = ptable.UserMailTable.SelectByUid(ctx, uid).OrderByConfId().First()
		return nil
	}); err != nil || m == nil {
		t.Fatalf("Query: m=%v err=%v", m, err)
	}
	if msg := catchPanic(t, func() { m.SetState(1) }); !strings.Contains(msg, "is not in a transaction") {
		t.Fatalf("Query 里查出来的行应该只读，实际: %q", msg)
	}
}
