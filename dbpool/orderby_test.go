package dbpool

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"pdbgen/dbctx"
	"pdbgen/ptable"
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

// TestListByUidOrderByConfId 生成的 ListBy…OrderBy… 在真实 PG 上：开区间、闭区间、上下界同时给都对；
// 排序列相同值时按 id 排，Desc 时整体倒过来；行数不超过 LIMIT；按主键排序的 ListOrderById 同样。
func TestListByUidOrderByConfId(t *testing.T) {
	setupTestDB(t)

	ctx := t.Context()
	uid := time.Now().UnixNano() + 300
	defer cleanupMail(t, ctx, uid)
	// conf_id: 1   2   2   3   5（两封 2 用来看相同值时的顺序）
	ids := seedMailsWithConfId(t, ctx, uid, 1, 2, 2, 3, 5)
	c1, c2a, c2b, c3, c5 := ids[0], ids[1], ids[2], ids[3], ids[4]

	for _, tc := range []struct {
		name   string
		clause dbctx.Clause[int32]
		want   []int64
	}{
		{"不加条件", dbctx.Clause[int32]{}, []int64{c1, c2a, c2b, c3, c5}},
		{"> 开区间", dbctx.Where(">", int32(2)), []int64{c3, c5}},
		{">= 闭区间", dbctx.Where(">=", int32(2)), []int64{c2a, c2b, c3, c5}},
		{"< 开区间", dbctx.Where("<", int32(2)), []int64{c1}},
		{"<= 闭区间", dbctx.Where("<=", int32(2)), []int64{c1, c2a, c2b}},
		{"[2, 5)", dbctx.Where(">=", int32(2)).And("<", 5), []int64{c2a, c2b, c3}},
		{"(1, 3]", dbctx.Where(">", int32(1)).And("<=", 3), []int64{c2a, c2b, c3}},
		{"上界写在前面", dbctx.Where("<=", int32(3)).And(">", 1), []int64{c2a, c2b, c3}},
		{"空区间", dbctx.Where(">", int32(3)).And("<", 5), nil},
		{"LIMIT", dbctx.Limit[int32](3), []int64{c1, c2a, c2b}},
		{"DESC 相同值按 id 倒序", dbctx.Where(">=", int32(2)).Desc(), []int64{c5, c3, c2b, c2a}},
		{"最新的两封", dbctx.Desc[int32]().Limit(2), []int64{c5, c3}},
		{"条件加 LIMIT", dbctx.Where(">", int32(1)).Limit(2), []int64{c2a, c2b}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []int64
			if err := Query(ctx, func(ctx context.Context) error {
				got = mailIds(ptable.UserMailTable.ListByUidOrderByConfId(ctx, uid, tc.clause))
				return nil
			}); err != nil {
				t.Fatalf("Query: %v", err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("期望 %v，实际 %v", tc.want, got)
			}
		})
	}

	// 按主键排序：只有一列排序，不再补 id。
	var byId []int64
	if err := Query(ctx, func(ctx context.Context) error {
		byId = mailIds(ptable.UserMailTable.ListOrderById(ctx, dbctx.Where(">", c1).And("<=", c5).Desc().Limit(3)))
		return nil
	}); err != nil {
		t.Fatalf("Query: %v", err)
	}
	if want := []int64{c5, c3, c2b}; !slices.Equal(byId, want) {
		t.Fatalf("ListOrderById 期望 %v，实际 %v", want, byId)
	}
}

// TestListByUidOrderByConfIdInTransaction 在事务里：查出来的行能改、会落库；改了条件列或排序列、
// 还没落库再查 panic（CheckPredicate）；带 LIMIT 时本事务有还没落库的删除也 panic（CheckNoPendingDelete），
// 不带 LIMIT 照常查、滤掉删除的行。
func TestListByUidOrderByConfIdInTransaction(t *testing.T) {
	setupTestDB(t)

	ctx := t.Context()
	uid := time.Now().UnixNano() + 400
	defer cleanupMail(t, ctx, uid)
	ids := seedMailsWithConfId(t, ctx, uid, 1, 2, 3)
	lock := ProcedureOptions{Lock: AdvisoryLock(uid)}

	if err := Procedure(ctx, lock, func(ctx context.Context) error {
		ms := ptable.UserMailTable.ListByUidOrderByConfId(ctx, uid, dbctx.Where(">=", int32(2)))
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
	msg := catchPanic(t, func() {
		_ = Procedure(ctx, lock, func(ctx context.Context) error {
			ms := ptable.UserMailTable.ListByUidOrderByConfId(ctx, uid, dbctx.Clause[int32]{})
			ms[0].SetConfId(9) // 排序列
			ptable.UserMailTable.ListByUidOrderByConfId(ctx, uid, dbctx.Clause[int32]{})
			return rollback
		})
	})
	if !strings.Contains(msg, "改了查询条件用到的列") {
		t.Fatalf("改了排序列再查应该 panic，实际: %q", msg)
	}

	msg = catchPanic(t, func() {
		_ = Procedure(ctx, lock, func(ctx context.Context) error {
			ptable.UserMailTable.DeleteById(ctx, ids[0])
			if ms := ptable.UserMailTable.ListByUidOrderByConfId(ctx, uid, dbctx.Clause[int32]{}); len(ms) != 2 {
				t.Errorf("不带 LIMIT 时应该照常查、滤掉删除的行，期望 2 封，实际 %d", len(ms))
			}
			ptable.UserMailTable.ListByUidOrderByConfId(ctx, uid, dbctx.Limit[int32](2))
			return rollback
		})
	})
	if !strings.Contains(msg, "标记了删除、还没落库") {
		t.Fatalf("有待删除的行时带 LIMIT 查应该 panic，实际: %q", msg)
	}
	if got := mailState(t, ctx, ids[0]); got != 0 {
		t.Fatalf("panic 之后删除不应该落库，实际 state=%d", got)
	}
}

// TestListOrderByQueryRowsAreReadOnly 在 dbpool.Query 里查出来的行只读（脱离事务），和别的查询一样。
func TestListOrderByQueryRowsAreReadOnly(t *testing.T) {
	setupTestDB(t)

	ctx := t.Context()
	uid := time.Now().UnixNano() + 500
	defer cleanupMail(t, ctx, uid)
	seedMailsWithConfId(t, ctx, uid, 1)

	var ms []*ptable.Mail
	if err := Query(ctx, func(ctx context.Context) error {
		ms = ptable.UserMailTable.ListByUidOrderByConfId(ctx, uid, dbctx.Limit[int32](1))
		return nil
	}); err != nil || len(ms) != 1 {
		t.Fatalf("Query: ms=%d err=%v", len(ms), err)
	}
	if msg := catchPanic(t, func() { ms[0].SetState(1) }); !strings.Contains(msg, "已脱离事务") {
		t.Fatalf("Query 里查出来的行应该只读，实际: %q", msg)
	}
}
