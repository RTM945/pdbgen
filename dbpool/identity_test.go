package dbpool

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"pdbgen/dbctx"
	"pdbgen/internal/example/ptable"
)

// 主键 0 表示"还没插入"。数据库里真有 id=0 的行（手工导入、COPY、OVERRIDING SYSTEM VALUE）时，不能把它当成新对象：
// 那样它不进身份表，也不核对锁。这里的行和触发器都建在事务里，最后回滚，不留在库里。

var errRollback = errors.New("rollback")

// inRolledBackTx 在持有 uid 的锁、最后一定回滚的事务里执行 fn，返回 fn 里的 SQL 错误（没有时为 nil）。
func inRolledBackTx(t *testing.T, uid int64, fn func(ctx context.Context, tx dbctx.SQLTx)) error {
	t.Helper()
	setupTestDB(t)
	err := withUID(t.Context(), uid, func(ctx context.Context) error {
		fn(ctx, dbctx.SQLTxFromCtx(ctx, ptable.DBName))
		return errRollback
	})
	switch {
	case errors.Is(err, errRollback):
		return nil
	case err == nil:
		return errors.New("the transaction committed, want a rollback")
	}
	return err
}

func insertWithID(t *testing.T, ctx context.Context, tx dbctx.SQLTx, id, uid int64) {
	t.Helper()
	if _, err := tx.Exec(ctx, `INSERT INTO public.user_red_envelope (id, uid, act_id, last_refresh_at, today_count, total)
		OVERRIDING SYSTEM VALUE VALUES ($1, $2, 1, 0, 0, 5)`, id, uid); err != nil {
		t.Fatal(err)
	}
}

// TestZeroIDRowIsRejected 查到 id=0 的行时结束事务，不管用哪种查询、有没有持有它的锁。
func TestZeroIDRowIsRejected(t *testing.T) {
	uid := time.Now().UnixNano()
	table := ptable.UserRedEnvelopeTable
	for name, query := range map[string]func(ctx context.Context){
		"主键":       func(ctx context.Context) { table.GetById(ctx, 0) },
		"唯一索引":     func(ctx context.Context) { table.GetByUidActId(ctx, uid, 1) },
		"GetAll":   func(ctx context.Context) { table.GetAll(ctx) },
		"Select 链": func(ctx context.Context) { table.SelectByUid(ctx, uid).OrderByActId().List() },
		"按主键删除":    func(ctx context.Context) { table.DeleteById(ctx, 0) },
	} {
		err := inRolledBackTx(t, 1, func(ctx context.Context, tx dbctx.SQLTx) {
			insertWithID(t, ctx, tx, 0, uid)
			query(ctx)
			t.Errorf("%s: 查到 id=0 的行应该结束事务", name)
		})
		if !errors.Is(err, dbctx.ErrZeroID) || !strings.Contains(err.Error(), `"user_red_envelope"`) {
			t.Errorf("%s: 期望 ErrZeroID，带上语句，实际 %v", name, err)
		}
	}
}

// TestInsertRejectsZeroID INSERT 返回的主键是 0（触发器改的）时结束事务，对象恢复成新对象。
func TestInsertRejectsZeroID(t *testing.T) {
	var v *ptable.RedEnvelope
	err := inRolledBackTx(t, 1, func(ctx context.Context, tx dbctx.SQLTx) {
		addTrigger(t, ctx, tx, "NEW.id := 0")
		v = ptable.NewRedEnvelope()
		v.SetUid(1)
		ptable.UserRedEnvelopeTable.Insert(ctx, v)
		t.Error("主键是 0 应该结束事务")
	})
	if !errors.Is(err, dbctx.ErrZeroID) {
		t.Errorf("期望 ErrZeroID，实际 %v", err)
	}
	v.SetTotal(1) // 还是新对象，能改
}

// TestNegativeIDIsNormal 只有 0 不行，负的主键照常：同一行一个对象，要持有锁才能改。
func TestNegativeIDIsNormal(t *testing.T) {
	uid := time.Now().UnixNano()
	if err := inRolledBackTx(t, uid, func(ctx context.Context, tx dbctx.SQLTx) {
		insertWithID(t, ctx, tx, -5, uid)
		insertWithID(t, ctx, tx, -6, uid+1)
		v := ptable.UserRedEnvelopeTable.GetByUidActId(ctx, uid, 1)
		if v == nil || v != ptable.UserRedEnvelopeTable.GetById(ctx, -5) {
			t.Error("同一行应该是同一个对象")
		}
		v.SetTotal(6)
		mustPanic(t, "is protected by the lock", func() { ptable.UserRedEnvelopeTable.GetById(ctx, -6).SetTotal(6) })
	}); err != nil {
		t.Fatal(err)
	}
}

// addTrigger 给 user_red_envelope 加一个 BEFORE INSERT 触发器，随事务回滚。
func addTrigger(t *testing.T, ctx context.Context, tx dbctx.SQLTx, body string) {
	t.Helper()
	for _, sql := range []string{
		"CREATE FUNCTION pg_temp.change_row() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN " + body + "; RETURN NEW; END $$",
		"CREATE TRIGGER change_row BEFORE INSERT ON public.user_red_envelope FOR EACH ROW EXECUTE FUNCTION pg_temp.change_row()",
	} {
		if _, err := tx.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
}

// TestInsertedRowTakesQueriedValue 触发器、手写 SQL 改了本事务插入的行：再次查到时对象换成库里的值，结果满足查询条件；
// 指针不变，之后照常改、照常回滚成插入前的样子。
func TestInsertedRowTakesQueriedValue(t *testing.T) {
	uid := time.Now().UnixNano()
	var v *ptable.RedEnvelope
	if err := inRolledBackTx(t, uid, func(ctx context.Context, tx dbctx.SQLTx) {
		addTrigger(t, ctx, tx, "NEW.act_id := 99")
		v = newEnvelope(ctx, uid, 17)
		if v.ActId() != 17 {
			t.Errorf("Insert 只回填主键，实际 act_id=%d", v.ActId())
		}
		if got := ptable.UserRedEnvelopeTable.GetByUidActId(ctx, uid, 99); got != v || got.ActId() != 99 {
			t.Errorf("应该是插入的对象，act_id 是库里的 99，实际 %v act_id=%d", got == v, got.ActId())
		}
		if _, err := tx.Exec(ctx, `UPDATE public.user_red_envelope SET total = 7 WHERE id = $1`, v.Id()); err != nil {
			t.Fatal(err)
		}
		ptable.UserRedEnvelopeTable.GetByUidActId(ctx, uid, 99)
		if v.Total() != 7 {
			t.Errorf("应该换成手写 SQL 改的 7，实际 %d", v.Total())
		}
		v.SetTotal(8)
		ptable.UserRedEnvelopeTable.GetByUidActId(ctx, uid, 99)
		if v.Total() != 8 {
			t.Errorf("本事务的修改不能丢，实际 %d", v.Total())
		}
	}); err != nil {
		t.Fatal(err)
	}
	if v.Id() != 0 || v.ActId() != 17 || v.Total() != 0 {
		t.Errorf("应该恢复成插入前的样子，实际 id=%d act_id=%d total=%d", v.Id(), v.ActId(), v.Total())
	}
}

// TestCopiedEntityCannotBeModified 按值拷贝出来的副本改了不会落库，所以改、删都 panic；原来的对象不受影响，
// 换成新值（refresh）、回滚恢复之后仍然是它自己。
func TestCopiedEntityCannotBeModified(t *testing.T) {
	uid := time.Now().UnixNano()
	id := insertEnvelope(t, uid)
	table := ptable.UserRedEnvelopeTable
	var v *ptable.RedEnvelope
	if err := withUID(t.Context(), uid, func(ctx context.Context) error {
		e := *table.GetById(ctx, id)
		mustPanic(t, "this object is a copy", func() { e.SetTotal(12) })
		mustPanic(t, "this object is a copy", func() { e.Delete() })

		fresh := ptable.NewRedEnvelope()
		fresh.SetUid(uid)
		other := *fresh
		mustPanic(t, "this object is a copy", func() { other.SetActId(2) })

		v = table.GetById(ctx, id)
		execOutside(t, `UPDATE public.user_red_envelope SET total = 3 WHERE id = $1`, id)
		table.GetByUidActId(ctx, uid, 1)
		v.SetTotal(v.Total() + 1)
		return errRollback
	}); !errors.Is(err, errRollback) {
		t.Fatal(err)
	}
	mustPanic(t, "is not in a transaction", func() { v.SetTotal(1) }) // 恢复之后不会被当成副本
	if v.Total() != 3 {
		t.Errorf("应该恢复成最后读到的 3，实际 %d", v.Total())
	}
}
