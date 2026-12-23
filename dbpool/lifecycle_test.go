package dbpool

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"pdbgen/dbctx"
	"pdbgen/internal/example/ptable"
)

// insertEnvelope 在自己的事务里插入一行 (uid, actId=1)，测试结束时删掉这个 uid 的所有行。
func insertEnvelope(t *testing.T, uid int64) (id int64) {
	t.Helper()
	setupTestDB(t)
	t.Cleanup(func() { cleanupRedEnvelope(t, context.Background(), uid) })
	if err := WithTx(t.Context(), func(ctx context.Context) error {
		id = newEnvelope(ctx, uid, 1).Id()
		return nil
	}); err != nil {
		t.Fatalf("准备数据失败: %v", err)
	}
	return id
}

func newEnvelope(ctx context.Context, uid int64, actID int32) *ptable.RedEnvelope {
	v := ptable.NewRedEnvelope()
	v.SetUid(uid)
	v.SetActId(actID)
	ptable.UserRedEnvelopeTable.Insert(ctx, v)
	return v
}

// execOutside 在事务外执行一条 SQL，相当于另一个连接上的写者。
func execOutside(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := active.Load().pool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func mustPanic(t *testing.T, want string, fn func()) {
	t.Helper()
	if got := catchPanic(t, fn); !strings.Contains(got, want) {
		t.Errorf("期望 panic 包含 %q，实际 %q", want, got)
	}
}

// 任务 1：实体的生命周期。新对象能改能插；查出来的能改（要持有锁）；标记删除之后、事务结束之后都不能改也不能插。

// TestDeletedEntityCannotBeReinserted 删除过的对象不能当新对象再插入，不管在同一个事务里还是提交之后。
func TestDeletedEntityCannotBeReinserted(t *testing.T) {
	uid := time.Now().UnixNano()
	id := insertEnvelope(t, uid)
	var v *ptable.RedEnvelope
	reinsert := func(ctx context.Context) {
		mustPanic(t, "Insert only accepts a new object", func() { ptable.UserRedEnvelopeTable.Insert(ctx, v) })
	}
	if err := withUID(t.Context(), uid, func(ctx context.Context) error {
		v = ptable.UserRedEnvelopeTable.GetById(ctx, id)
		v.Delete()
		reinsert(ctx)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := withUID(t.Context(), uid, func(ctx context.Context) error { reinsert(ctx); return nil }); err != nil {
		t.Fatal(err)
	}
	if n, err := countRedEnvelope(t.Context(), uid); err != nil || n != 0 {
		t.Errorf("应该 0 行，实际 %d err=%v", n, err)
	}
}

// TestDeletedEntityCannotPolluteIdentityMap 删除过的对象带着旧主键：以前重新插入会占住身份表里旧主键的位置，
// GetById(旧 id) 查到的是新的行。
func TestDeletedEntityCannotPolluteIdentityMap(t *testing.T) {
	uid := time.Now().UnixNano()
	id := insertEnvelope(t, uid)
	var old *ptable.RedEnvelope
	if err := withUID(t.Context(), uid, func(ctx context.Context) error {
		old = ptable.UserRedEnvelopeTable.GetById(ctx, id)
		old.Delete()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := withUID(t.Context(), uid, func(ctx context.Context) error {
		_ = catchPanic(t, func() { ptable.UserRedEnvelopeTable.Insert(ctx, old) })
		fresh := newEnvelope(ctx, uid, 1)
		if got := ptable.UserRedEnvelopeTable.GetById(ctx, id); got != nil {
			t.Errorf("删掉的 id=%d 不应该查得到，实际查到 id=%d", id, got.Id())
		}
		if got := ptable.UserRedEnvelopeTable.GetById(ctx, fresh.Id()); got != fresh {
			t.Errorf("新行应该是刚插入的对象，实际 %v", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestDeletedEntityCannotBeModified 删除提交之后再改、再删都 panic。
func TestDeletedEntityCannotBeModified(t *testing.T) {
	uid := time.Now().UnixNano()
	id := insertEnvelope(t, uid)
	var v *ptable.RedEnvelope
	if err := withUID(t.Context(), uid, func(ctx context.Context) error {
		v = ptable.UserRedEnvelopeTable.GetById(ctx, id)
		v.Delete()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	mustPanic(t, "has been deleted", func() { v.SetTotal(6) })
	mustPanic(t, "is not in a transaction", func() { v.Delete() })
}

// TestPendingDeleteEntityMutation 标记了删除、还没落库时：再改 panic（改了也不会落库），重复删除没有影响。
func TestPendingDeleteEntityMutation(t *testing.T) {
	uid := time.Now().UnixNano()
	id := insertEnvelope(t, uid)
	if err := withUID(t.Context(), uid, func(ctx context.Context) error {
		v := ptable.UserRedEnvelopeTable.GetById(ctx, id)
		v.SetTotal(1)
		v.Delete()
		v.Delete()
		mustPanic(t, "has been deleted", func() { v.SetTotal(5) })
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := countRedEnvelope(t.Context(), uid); err != nil || n != 0 {
		t.Errorf("应该 0 行，实际 %d err=%v", n, err)
	}
}

// TestDeleteRollbackRestoresEntity 删除后回滚：对象恢复成删除前的样子，但事务已经结束，不能再改；在新事务里查出来的能改。
func TestDeleteRollbackRestoresEntity(t *testing.T) {
	uid := time.Now().UnixNano()
	id := insertEnvelope(t, uid)
	rollback := errors.New("rollback")
	var v *ptable.RedEnvelope
	if err := withUID(t.Context(), uid, func(ctx context.Context) error {
		v = ptable.UserRedEnvelopeTable.GetById(ctx, id)
		v.SetTotal(5)
		v.Delete()
		return rollback
	}); !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	if v.IsDeleted() || v.Total() != 0 || v.Id() != id {
		t.Errorf("应该恢复成删除前的样子: deleted=%v total=%d id=%d", v.IsDeleted(), v.Total(), v.Id())
	}
	mustPanic(t, "is not in a transaction", func() { v.SetTotal(6) })
	if err := withUID(t.Context(), uid, func(ctx context.Context) error {
		mustPanic(t, "Insert only accepts a new object", func() { ptable.UserRedEnvelopeTable.Insert(ctx, v) })
		ptable.UserRedEnvelopeTable.GetById(ctx, id).SetTotal(7)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestInsertThenDeleteCommit 同一事务里插入再删除，提交后：一行都没有，对象是已删除的，不能再用。
func TestInsertThenDeleteCommit(t *testing.T) {
	setupTestDB(t)
	uid := time.Now().UnixNano()
	var v *ptable.RedEnvelope
	if err := WithTx(t.Context(), func(ctx context.Context) error {
		v = newEnvelope(ctx, uid, 1)
		v.Delete()
		if ptable.UserRedEnvelopeTable.GetById(ctx, v.Id()) != nil {
			t.Error("删掉之后不应该查得到")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	mustPanic(t, "has been deleted", func() { v.SetTotal(1) })
	if n, err := countRedEnvelope(t.Context(), uid); err != nil || n != 0 {
		t.Errorf("应该 0 行，实际 %d err=%v", n, err)
	}
}

// TestInsertThenDeleteRollback 同一事务里插入再删除，然后回滚：对象回到插入前，还是新对象，可以改、可以重新插入。
func TestInsertThenDeleteRollback(t *testing.T) {
	setupTestDB(t)
	uid := time.Now().UnixNano()
	defer cleanupRedEnvelope(t, context.Background(), uid)
	rollback := errors.New("rollback")
	var v *ptable.RedEnvelope
	if err := WithTx(t.Context(), func(ctx context.Context) error {
		v = newEnvelope(ctx, uid, 1)
		v.Delete()
		return rollback
	}); !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	if v.Id() != 0 || v.IsDeleted() {
		t.Fatalf("应该回到插入前: id=%d deleted=%v", v.Id(), v.IsDeleted())
	}
	v.SetTotal(3)
	if err := WithTx(t.Context(), func(ctx context.Context) error {
		ptable.UserRedEnvelopeTable.Insert(ctx, v)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := selectRedEnvelope(t, t.Context(), uid, 1); got.Id() != v.Id() || got.Total() != 3 {
		t.Errorf("重新插入的行不对: %v", got)
	}
}

// TestUnknownCommitEntityLifecycle COMMIT 结果不确定时，这批对象（插入的、改过的、删除的）保持原样，但都不能再用。
func TestUnknownCommitEntityLifecycle(t *testing.T) {
	uid := time.Now().UnixNano()
	id := insertEnvelope(t, uid)
	reopen(t, func(c *Config) { c.CommitTimeout = 300 * time.Millisecond })
	var inserted, updated, deleted *ptable.RedEnvelope
	err := withUID(t.Context(), uid, func(ctx context.Context) error {
		updated = ptable.UserRedEnvelopeTable.GetById(ctx, id)
		updated.SetTotal(5)
		inserted = newEnvelope(ctx, uid, 2)
		deleted = newEnvelope(ctx, uid, 3)
		deleted.Delete()
		return slowCommit(ctx, 2)
	})
	if !errors.Is(err, ErrCommitUnknown) {
		t.Fatalf("期望 ErrCommitUnknown，实际 %v", err)
	}
	if updated.Total() != 5 || inserted.Id() == 0 || !deleted.IsDeleted() {
		t.Errorf("结果不确定时不应该回滚内存: total=%d id=%d deleted=%v", updated.Total(), inserted.Id(), deleted.IsDeleted())
	}
	mustPanic(t, "is not in a transaction", func() { updated.SetTotal(6) })
	mustPanic(t, "is not in a transaction", func() { inserted.SetTotal(6) })
	mustPanic(t, "has been deleted", func() { deleted.SetTotal(6) })
	if err := WithTx(t.Context(), func(ctx context.Context) error {
		for _, v := range []*ptable.RedEnvelope{updated, inserted, deleted} {
			mustPanic(t, "Insert only accepts a new object", func() { ptable.UserRedEnvelopeTable.Insert(ctx, v) })
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// slowCommit 让这个事务的 COMMIT 在服务端多花 seconds 秒：延迟触发器在 COMMIT 时才执行。
func slowCommit(ctx context.Context, seconds float64) error {
	tx := dbctx.SQLTxFromCtx(ctx, ptable.DBName)
	for _, sql := range []string{
		`SET LOCAL statement_timeout = 0`,
		`CREATE TEMP TABLE slow_commit (a float8) ON COMMIT DROP`,
		`CREATE OR REPLACE FUNCTION pg_temp.slow_commit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_sleep(NEW.a); RETURN NULL; END $$`,
		`CREATE CONSTRAINT TRIGGER slow_commit AFTER INSERT ON slow_commit DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION pg_temp.slow_commit()`,
	} {
		if _, err := tx.Exec(ctx, sql); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `INSERT INTO slow_commit VALUES ($1)`, seconds)
	return err
}

// 任务 2：预算到期、调用方取消。COMMIT 发出去之前看到了就回滚，发出去之后只等结果。

// rolledBackBy 跑一个 Procedure，核对它以 want 失败、按回滚处理：钩子、统计、uid 名下的行数。
func rolledBackBy(t *testing.T, ctx context.Context, uid int64, timeout time.Duration, want error, rows int, fn func(context.Context)) {
	t.Helper()
	before := ReadStats().Procedures
	var committed, rolledBack bool
	err := Procedure(ctx, ProcedureOptions{Timeout: timeout, Lock: AdvisoryLock(uid)}, func(ctx context.Context) error {
		dbctx.AfterCommit(ctx, func(context.Context) { committed = true })
		dbctx.AfterRollback(ctx, func(context.Context) { rolledBack = true })
		fn(ctx)
		return nil
	})
	timedOut := want == ErrTimeout
	if !errors.Is(err, want) || errors.Is(err, ErrTimeout) != timedOut || errors.Is(err, context.DeadlineExceeded) != timedOut || errors.Is(err, ErrCommitUnknown) {
		t.Errorf("期望 %v，实际 %v", want, err)
	}
	if committed || !rolledBack {
		t.Errorf("应该按回滚处理: AfterCommit=%v AfterRollback=%v", committed, rolledBack)
	}
	after := ReadStats().Procedures
	if after.Committed != before.Committed || after.TimedOut-before.TimedOut+after.Failed-before.Failed != 1 || (after.TimedOut != before.TimedOut) != timedOut {
		t.Errorf("统计不对: %+v → %+v", before, after)
	}
	if n, err := countRedEnvelope(context.Background(), uid); err != nil || n != rows {
		t.Errorf("期望库里 %d 行，实际 %d 行 err=%v", rows, n, err)
	}
}

// TestExpiredBudgetBeforeCommitRollsBack 回调没理会预算到期、返回了 nil，有待落库的修改：不提交，内存恢复。
func TestExpiredBudgetBeforeCommitRollsBack(t *testing.T) {
	uid := time.Now().UnixNano()
	id := insertEnvelope(t, uid)
	var v *ptable.RedEnvelope
	rolledBackBy(t, t.Context(), uid, 500*time.Millisecond, ErrTimeout, 1, func(ctx context.Context) {
		v = ptable.UserRedEnvelopeTable.GetById(ctx, id)
		v.SetTotal(5)
		<-ctx.Done()
	})
	if v.Total() != 0 || selectRedEnvelope(t, t.Context(), uid, 1).Total() != 0 {
		t.Error("内存和库里都应该是原来的值")
	}
}

// TestExpiredBudgetAfterInsertRollsBack 只有 Insert：它当场执行，之后没有要 flush 的 SQL，以前会照常提交。
func TestExpiredBudgetAfterInsertRollsBack(t *testing.T) {
	setupTestDB(t)
	uid := time.Now().UnixNano()
	defer cleanupRedEnvelope(t, context.Background(), uid)
	var v *ptable.RedEnvelope
	rolledBackBy(t, t.Context(), uid, 500*time.Millisecond, ErrTimeout, 0, func(ctx context.Context) {
		v = newEnvelope(ctx, uid, 1)
		<-ctx.Done()
	})
	if v.Id() != 0 {
		t.Errorf("应该回到插入前，实际 id=%d", v.Id())
	}
}

// TestExpiredBudgetWithoutDirtyRecords 什么都没改的事务超过预算也返回 ErrTimeout。
func TestExpiredBudgetWithoutDirtyRecords(t *testing.T) {
	setupTestDB(t)
	rolledBackBy(t, t.Context(), time.Now().UnixNano(), 300*time.Millisecond, ErrTimeout, 0, func(ctx context.Context) { <-ctx.Done() })
}

// TestCallerCancelBeforeCommit 调用方在提交之前取消了：不提交，错误是 context.Canceled，不带 ErrTimeout。
func TestCallerCancelBeforeCommit(t *testing.T) {
	setupTestDB(t)
	uid := time.Now().UnixNano()
	defer cleanupRedEnvelope(t, context.Background(), uid)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rolledBackBy(t, ctx, uid, 0, context.Canceled, 0, func(ctx context.Context) {
		newEnvelope(ctx, uid, 1)
		cancel()
	})
}

// TestBusinessErrorSurvivesTimeout 预算到期之后业务返回了自己的错误：原样返回，不换成 ErrTimeout。
func TestBusinessErrorSurvivesTimeout(t *testing.T) {
	setupTestDB(t)
	business := errors.New("business failed")
	err := Procedure(t.Context(), ProcedureOptions{Timeout: 300 * time.Millisecond}, func(ctx context.Context) error {
		<-ctx.Done()
		return business
	})
	if err != business {
		t.Errorf("期望业务错误原样返回，实际 %v", err)
	}
}

// TestTimeoutDuringFlush 预算在 flush 的 UPDATE 等行锁时到期。
func TestTimeoutDuringFlush(t *testing.T) {
	uid := time.Now().UnixNano()
	id := insertEnvelope(t, uid)
	blocker, err := active.Load().pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(context.Background()) }()
	if _, err := blocker.Exec(t.Context(), `SELECT 1 FROM user_red_envelope WHERE id = $1 FOR UPDATE`, id); err != nil {
		t.Fatal(err)
	}
	var v *ptable.RedEnvelope
	rolledBackBy(t, t.Context(), uid, 500*time.Millisecond, ErrTimeout, 1, func(ctx context.Context) {
		v = ptable.UserRedEnvelopeTable.GetById(ctx, id)
		v.SetTotal(5)
	})
	if v.Total() != 0 {
		t.Errorf("内存应该恢复，实际 total=%d", v.Total())
	}
}

// TestCommitIgnoresCancellationAfterCommitDecision COMMIT 发出去之后预算到期、调用方取消，都不影响等结果。
func TestCommitIgnoresCancellationAfterCommitDecision(t *testing.T) {
	setupTestDB(t)
	for name, tc := range map[string]struct{ timeout, cancelAfter time.Duration }{
		"预算到期":  {600 * time.Millisecond, time.Hour},
		"调用方取消": {0, 600 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			uid := time.Now().UnixNano()
			defer cleanupRedEnvelope(t, context.Background(), uid)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			time.AfterFunc(tc.cancelAfter, cancel)
			committed := false
			err := Procedure(ctx, ProcedureOptions{Timeout: tc.timeout}, func(ctx context.Context) error {
				dbctx.AfterCommit(ctx, func(ctx context.Context) { committed = ctx.Err() == nil })
				newEnvelope(ctx, uid, 1)
				return slowCommit(ctx, 1)
			})
			if err != nil || !committed {
				t.Errorf("应该提交成功: err=%v AfterCommit=%v", err, committed)
			}
			if n, err := countRedEnvelope(t.Context(), uid); err != nil || n != 1 {
				t.Errorf("应该落库 1 行，实际 %d err=%v", n, err)
			}
		})
	}
}

// 任务 3：READ COMMITTED 下，事务里再次查到同一行时库里的值可能已经被别人改过。
// 没改过的对象换成新值，改过的返回 ErrRowChanged；指针始终是同一个。

const setActTotal = `UPDATE "public"."user_red_envelope" SET act_id = $2, total = $3 WHERE id = $1`

// TestIdentityMapAfterExternalUpdate 再查到时换成新值，在新值上继续改；回滚后恢复成最后一次读到的值。
func TestIdentityMapAfterExternalUpdate(t *testing.T) {
	uid := time.Now().UnixNano()
	id := insertEnvelope(t, uid)
	rollback := errors.New("rollback")
	for _, result := range []error{rollback, nil} {
		execOutside(t, setActTotal, id, 1, 0)
		var a *ptable.RedEnvelope
		err := withUID(t.Context(), uid, func(ctx context.Context) error {
			a = ptable.UserRedEnvelopeTable.GetById(ctx, id)
			execOutside(t, setActTotal, id, 2, 50)
			b := ptable.UserRedEnvelopeTable.GetByUidActId(ctx, uid, 2)
			if a != b || b.ActId() != 2 || b.Total() != 50 {
				t.Errorf("应该是同一个对象、换成库里的新值: same=%v act=%d total=%d", a == b, b.ActId(), b.Total())
			}
			b.SetTotal(b.Total() + 1)
			return result
		})
		if !errors.Is(err, result) {
			t.Fatal(err)
		}
		if result != nil && a.Total() != 50 {
			t.Errorf("回滚后应该恢复成最后一次读到的值 50，实际 %d", a.Total())
		}
	}
	if v := selectRedEnvelope(t, t.Context(), uid, 2); v.Total() != 51 {
		t.Errorf("应该在新值上加 1 得到 51，实际 %d", v.Total())
	}
}

// TestIdentityMapAfterExternalDelete 行被别人删了：按条件查不到；GetById 命中身份表，仍然返回读过的对象
// （不发 SQL）；改它的话 flush 时返回 ErrRowNotFound。
func TestIdentityMapAfterExternalDelete(t *testing.T) {
	uid := time.Now().UnixNano()
	id := insertEnvelope(t, uid)
	err := withUID(t.Context(), uid, func(ctx context.Context) error {
		v := ptable.UserRedEnvelopeTable.GetById(ctx, id)
		execOutside(t, `DELETE FROM user_red_envelope WHERE id = $1`, id)
		if ptable.UserRedEnvelopeTable.GetByUidActId(ctx, uid, 1) != nil {
			t.Error("按条件查应该查不到")
		}
		if ptable.UserRedEnvelopeTable.GetById(ctx, id) != v {
			t.Error("GetById 应该命中身份表")
		}
		v.SetTotal(1)
		return nil
	})
	if !errors.Is(err, ErrRowNotFound) {
		t.Errorf("期望 ErrRowNotFound，实际 %v", err)
	}
}

// TestDirtyRecordNotOverwritten 本事务改过的对象不会被库里的新值覆盖，也不会拿旧值算出来的结果盖掉别人的修改：
// 返回 ErrRowChanged，整个事务回滚。库里没变时本事务的修改照常保留。
func TestDirtyRecordNotOverwritten(t *testing.T) {
	uid := time.Now().UnixNano()
	id := insertEnvelope(t, uid)
	var v *ptable.RedEnvelope
	err := withUID(t.Context(), uid, func(ctx context.Context) error {
		v = ptable.UserRedEnvelopeTable.GetById(ctx, id)
		v.SetTotal(7)
		if ptable.UserRedEnvelopeTable.GetByUidActId(ctx, uid, 1) != v || v.Total() != 7 {
			t.Errorf("库里没变，修改应该保留: total=%d", v.Total())
		}
		execOutside(t, setActTotal, id, 1, 50)
		ptable.UserRedEnvelopeTable.GetByUidActId(ctx, uid, 1)
		t.Error("应该在查询时就结束事务")
		return nil
	})
	if !errors.Is(err, ErrRowChanged) {
		t.Errorf("期望 ErrRowChanged，实际 %v", err)
	}
	if v.Total() != 0 {
		t.Errorf("内存应该恢复，实际 total=%d", v.Total())
	}
	if got := selectRedEnvelope(t, t.Context(), uid, 1).Total(); got != 50 {
		t.Errorf("别人的修改应该还在，实际 total=%d", got)
	}
}

// TestSwallowedRowChangedStillRollsBack 业务在回调里 recover 了 ErrRowChanged，事务也不能提交：改过的对象是按旧值算的。
func TestSwallowedRowChangedStillRollsBack(t *testing.T) {
	uid := time.Now().UnixNano()
	id := insertEnvelope(t, uid)
	err := withUID(t.Context(), uid, func(ctx context.Context) error {
		ptable.UserRedEnvelopeTable.GetById(ctx, id).SetTotal(5)
		execOutside(t, `UPDATE public.user_red_envelope SET total = 100 WHERE id = $1`, id)
		catchPanic(t, func() { ptable.UserRedEnvelopeTable.GetByUidActId(ctx, uid, 1) })
		return nil
	})
	if !errors.Is(err, ErrRowChanged) {
		t.Errorf("期望 ErrRowChanged，实际 %v", err)
	}
	if v := selectRedEnvelope(t, t.Context(), uid, 1); v.Total() != 100 {
		t.Errorf("别人的修改应该还在，实际 total=%d", v.Total())
	}
}

// TestQueryResultMatchesPredicate 任务书里的场景：A 不持锁读一封邮件，B 持锁把 conf_id 改成 99 并提交，
// A 再查 conf_id=99。返回的对象必须满足条件，并且仍然只读。TestForeignRecordReadConsistency 是同一个场景的其余部分。
func TestQueryResultMatchesPredicate(t *testing.T) {
	setupTestDB(t)
	uid := time.Now().UnixNano()
	id := seedMail(t, t.Context(), uid)
	defer cleanupMail(t, context.Background(), uid)
	if err := WithTx(t.Context(), func(ctx context.Context) error {
		first := ptable.UserMailTable.GetById(ctx, id)
		if err := withUID(t.Context(), uid, func(ctx context.Context) error {
			ptable.UserMailTable.GetById(ctx, id).SetConfId(99)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		got := ptable.UserMailTable.ListByUidConfId(ctx, uid, 99)
		if len(got) != 1 || got[0] != first || got[0].ConfId() != 99 {
			t.Errorf("应该返回同一个对象，conf_id=99，实际 %v", got)
		}
		if got := ptable.UserMailTable.ListByUidConfId(ctx, uid, 0); len(got) != 0 {
			t.Errorf("conf_id=0 应该查不到，实际 %v", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestForeignRecordReadConsistency 没持有锁的行换成新值之后仍然只读；别人把 lock 列改成本事务持有的那把锁之后就能改，
// 反过来，本来能改的行转给了别人就变成只读。
func TestForeignRecordReadConsistency(t *testing.T) {
	setupTestDB(t)
	mine := time.Now().UnixNano()
	other := mine + 1
	a, b := seedMail(t, t.Context(), other), seedMail(t, t.Context(), mine)
	defer cleanupMail(t, context.Background(), mine, other)
	if err := withUID(t.Context(), mine, func(ctx context.Context) error {
		foreign, owned := ptable.UserMailTable.GetById(ctx, a), ptable.UserMailTable.GetById(ctx, b)
		execOutside(t, `UPDATE user_mail SET state = 8 WHERE id = $1`, a)
		ptable.UserMailTable.ListByUidConfId(ctx, other, 0)
		if foreign.State() != 8 {
			t.Errorf("应该换成新值，实际 state=%d", foreign.State())
		}
		mustPanic(t, "does not hold that lock", func() { foreign.SetState(9) })

		execOutside(t, `UPDATE user_mail SET uid = $2 WHERE id = $1`, a, mine)
		execOutside(t, `UPDATE user_mail SET uid = $2 WHERE id = $1`, b, other)
		ptable.UserMailTable.ListByUidConfId(ctx, mine, 0)
		ptable.UserMailTable.ListByUidConfId(ctx, other, 0)
		foreign.SetState(9)
		mustPanic(t, "does not hold that lock", func() { owned.SetState(9) })
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := mailState(t, t.Context(), a); got != 9 {
		t.Errorf("归本事务之后的修改应该落库，实际 state=%d", got)
	}
}

// TestOwnedRecordIdentityConsistency 持有锁、没有别的写者：各种查询都是同一个对象，查询不影响本事务的修改，
// 插入的行也一样。
func TestOwnedRecordIdentityConsistency(t *testing.T) {
	uid := time.Now().UnixNano()
	id := insertEnvelope(t, uid)
	if err := withUID(t.Context(), uid, func(ctx context.Context) error {
		a := ptable.UserRedEnvelopeTable.GetById(ctx, id)
		a.SetTotal(7)
		b := newEnvelope(ctx, uid, 3)
		b.SetTotal(8)
		table := ptable.UserRedEnvelopeTable
		if table.GetByUidActId(ctx, uid, 1) != a || table.GetByUidActId(ctx, uid, 3) != b || table.GetById(ctx, b.Id()) != b {
			t.Error("同一行应该是同一个对象")
		}
		if l := table.SelectByUid(ctx, uid).OrderByActId().List(); len(l) != 2 || l[0] != a || l[1] != b {
			t.Errorf("Select 应该返回同样的对象: %v", l)
		}
		if a.Total() != 7 || b.Total() != 8 {
			t.Errorf("本事务的修改不应该丢: %d %d", a.Total(), b.Total())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if a, b := selectRedEnvelope(t, t.Context(), uid, 1), selectRedEnvelope(t, t.Context(), uid, 3); a.Total() != 7 || b.Total() != 8 {
		t.Errorf("修改应该落库: %d %d", a.Total(), b.Total())
	}
}

// TestSelectAfterExternalUpdate Select 链走同一条路径：范围、排序、LIMIT 按新值算，返回的对象也是新值。
func TestSelectAfterExternalUpdate(t *testing.T) {
	uid := time.Now().UnixNano()
	id := insertEnvelope(t, uid)
	if err := withUID(t.Context(), uid, func(ctx context.Context) error {
		other := newEnvelope(ctx, uid, 5)
		v := ptable.UserRedEnvelopeTable.GetById(ctx, id)
		execOutside(t, setActTotal, id, 9, 50)
		if got := ptable.UserRedEnvelopeTable.SelectByUid(ctx, uid).WhereActId(">=", 5).OrderByActId().Desc().List(); len(got) != 2 || got[0] != v || got[1] != other || v.ActId() != 9 {
			t.Errorf("应该按 act_id 倒序返回 9、5，实际 %v", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// 任务 5、6、7：COMMIT 的结果、Query 的预算、事务结束后的 ctx。

// TestCommitDeferredConstraintFailure COMMIT 时 PostgreSQL 报错（延迟约束）：结果确定是没提交，按回滚处理。
func TestCommitDeferredConstraintFailure(t *testing.T) {
	setupTestDB(t)
	before := ReadStats().Procedures
	var rolledBack bool
	err := WithTx(t.Context(), func(ctx context.Context) error {
		dbctx.AfterRollback(ctx, func(context.Context) { rolledBack = true })
		tx := dbctx.SQLTxFromCtx(ctx, ptable.DBName)
		if _, err := tx.Exec(ctx, `CREATE TEMP TABLE deferred_probe (a int UNIQUE DEFERRABLE INITIALLY DEFERRED) ON COMMIT DROP`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO deferred_probe VALUES (1), (1)`)
		return err
	})
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != "23505" || errors.Is(err, ErrCommitUnknown) {
		t.Errorf("期望 23505、不带 ErrCommitUnknown，实际 %v", err)
	}
	if !rolledBack {
		t.Error("确定没提交，应该执行 AfterRollback")
	}
	if after := ReadStats().Procedures; after.Failed != before.Failed+1 || after.Unknown != before.Unknown {
		t.Errorf("应该记进 Failed: %+v → %+v", before, after)
	}
}

// TestCommitConnectionLost 连接断在 COMMIT 发出去之前，确定没提交；断在等结果的时候，不知道提交了没有。
func TestCommitConnectionLost(t *testing.T) {
	setupTestDB(t)

	t.Run("发出去之前", func(t *testing.T) {
		var rolledBack bool
		err := WithTx(t.Context(), func(ctx context.Context) error {
			dbctx.AfterRollback(ctx, func(context.Context) { rolledBack = true })
			_, _ = dbctx.SQLTxFromCtx(ctx, ptable.DBName).Exec(ctx, `SELECT pg_terminate_backend(pg_backend_pid())`)
			return nil // 业务吞掉了错误
		})
		if err == nil || errors.Is(err, ErrCommitUnknown) || !rolledBack {
			t.Errorf("应该按回滚处理: err=%v AfterRollback=%v", err, rolledBack)
		}
	})

	t.Run("等结果的时候", func(t *testing.T) {
		var hooks int
		var pid int
		err := WithTx(t.Context(), func(ctx context.Context) error {
			dbctx.AfterCommit(ctx, func(context.Context) { hooks++ })
			dbctx.AfterRollback(ctx, func(context.Context) { hooks++ })
			if err := slowCommit(ctx, 20); err != nil { // COMMIT 停在服务端，这时从另一条连接断开它
				return err
			}
			tx := dbctx.SQLTxFromCtx(ctx, ptable.DBName)
			if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
				return err
			}
			pool := active.Load().pool
			time.AfterFunc(500*time.Millisecond, func() {
				_, _ = pool.Exec(context.Background(), `SELECT pg_terminate_backend($1)`, pid)
			})
			return nil
		})
		if !errors.Is(err, ErrCommitUnknown) || hooks != 0 {
			t.Errorf("期望 ErrCommitUnknown、两种钩子都不执行: err=%v 执行了 %d 个", err, hooks)
		}
	})
}

// TestCommitResponseLost 数据库提交了，结果丢在路上：返回 ErrCommitUnknown，内存保留改后的值，不跑任何钩子，
// 实体脱离事务，连接断开不还回池，之后的事务不受影响。
func TestCommitResponseLost(t *testing.T) {
	setupTestDB(t)
	link := openSlow(t, time.Nanosecond, nil)
	uid := time.Now().UnixNano()
	id := insertEnvelope(t, uid)

	var hooks int
	var changed, added *ptable.RedEnvelope
	link.LoseCommits.Store(1)
	err := withUID(t.Context(), uid, func(ctx context.Context) error {
		dbctx.AfterCommit(ctx, func(context.Context) { hooks++ })
		dbctx.AfterRollback(ctx, func(context.Context) { hooks++ })
		changed = ptable.UserRedEnvelopeTable.GetById(ctx, id)
		changed.SetTotal(77)
		added = newEnvelope(ctx, uid, 99)
		return nil
	})
	if !errors.Is(err, ErrCommitUnknown) || hooks != 0 {
		t.Fatalf("应该返回 ErrCommitUnknown，不跑钩子，实际 err=%v 执行了 %d 个", err, hooks)
	}
	if changed.Total() != 77 || added.Id() == 0 {
		t.Errorf("内存不应该回滚: total=%d id=%d", changed.Total(), added.Id())
	}
	mustPanic(t, "is not in a transaction", func() { changed.SetTotal(78) })
	mustPanic(t, "is not in a transaction", func() { added.SetTotal(78) })
	waitIdle(t)

	if err := withUID(t.Context(), uid, func(ctx context.Context) error { // 重试前先看库里：两处都提交了
		if got := ptable.UserRedEnvelopeTable.GetById(ctx, id); got.Total() != 77 {
			t.Errorf("库里 total=%d，期望 77", got.Total())
		}
		if ptable.UserRedEnvelopeTable.GetByUidActId(ctx, uid, 99) == nil {
			t.Error("库里应该有新插入的行")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if s := ReadStats().Procedures; s.Unknown != 1 {
		t.Errorf("Unknown 计数是 %d，期望 1", s.Unknown)
	}
}

// TestCommitSerializationFailure COMMIT 时报 40001（事务自己改成了 SERIALIZABLE）：确定没提交，调用方拿得到 SQLSTATE。
func TestCommitSerializationFailure(t *testing.T) {
	setupTestDB(t)
	pool := active.Load().pool
	execOutside(t, `CREATE TABLE write_skew (id int, v int)`)
	defer func() { _, _ = pool.Exec(context.Background(), `DROP TABLE write_skew`) }()
	other, err := pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Rollback(context.Background()) }()
	readThenInsert := func(ctx context.Context, tx dbctx.SQLTx, id int) error {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM write_skew`).Scan(&n); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO write_skew VALUES ($1, $2)`, id, n)
		return err
	}
	rolledBack := false
	err = WithTx(t.Context(), func(ctx context.Context) error {
		dbctx.AfterRollback(ctx, func(context.Context) { rolledBack = true })
		tx := dbctx.SQLTxFromCtx(ctx, ptable.DBName)
		if _, err := tx.Exec(ctx, `SET TRANSACTION ISOLATION LEVEL SERIALIZABLE`); err != nil {
			return err
		}
		if err := readThenInsert(ctx, tx, 1); err != nil {
			return err
		}
		if err := readThenInsert(ctx, other, 2); err != nil {
			return err
		}
		return other.Commit(ctx)
	})
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != "40001" || errors.Is(err, ErrCommitUnknown) || !rolledBack {
		t.Errorf("期望 40001、按回滚处理，实际 err=%v AfterRollback=%v", err, rolledBack)
	}
}

// safeToRetryError 是 pgx 说可以放心重试的错误。COMMIT 发出去之后连接断开时 pgx 报的也是它，所以不能相信。
type safeToRetryError struct{}

func (safeToRetryError) Error() string     { return "conn closed" }
func (safeToRetryError) SafeToRetry() bool { return true }

// TestNotCommitted COMMIT 的错误分类：能证明没提交的才按回滚处理，其余都是结果不确定。错误是构造的；
// 真实的库上能产生的（延迟约束、串行化失败、连接断开、等超时）见 TestCommit*。
func TestNotCommitted(t *testing.T) {
	pg := func(severity, code string) error { return &pgconn.PgError{SeverityUnlocalized: severity, Code: code} }
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"成功":                 {nil, false},
		"COMMIT 变成 ROLLBACK": {pgx.ErrTxCommitRollback, true},
		"延迟约束":               {pg("ERROR", "23505"), true},
		"序列化失败":              {pg("ERROR", "40001"), true},
		"死锁":                 {pg("ERROR", "40P01"), true},
		"包装过的":               {fmt.Errorf("commit: %w", pg("ERROR", "23503")), true},
		"管理员断开连接":            {pg("FATAL", "57P01"), false},
		"数据库崩溃":              {pg("PANIC", "XX000"), false},
		"08007 事务结果未知":       {pg("ERROR", "08007"), false},
		"40003 语句是否完成未知":     {pg("ERROR", "40003"), false},
		"没有发出去":              {fmt.Errorf("%w: %w", errCommitNotSent, safeToRetryError{}), true},
		"pgx 说可以重试":          {safeToRetryError{}, false},
		"代理报的错":              {&pgconn.PgError{Severity: "ERROR", Code: "08P01"}, false},
		"连接断开":               {io.ErrUnexpectedEOF, false},
		"等超时":                {context.DeadlineExceeded, false},
	} {
		if got := notCommitted(tc.err); got != tc.want {
			t.Errorf("%s: 期望 %v，实际 %v", name, tc.want, got)
		}
	}
}

// TestExpiredQueryBudget Query 的回调超过预算、或者调用方取消了，即使回调没有返回错误也不算成功。
func TestExpiredQueryBudget(t *testing.T) {
	reopen(t, func(c *Config) { c.TransactionTimeout = 300 * time.Millisecond })
	err := Query(t.Context(), func(context.Context) error {
		time.Sleep(400 * time.Millisecond)
		return nil
	})
	if !errors.Is(err, ErrTimeout) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("期望 ErrTimeout，实际 %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	err = Query(ctx, func(context.Context) error { cancel(); return nil })
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrTimeout) {
		t.Errorf("期望 context.Canceled，实际 %v", err)
	}
	business := errors.New("business failed")
	if err := Query(t.Context(), func(ctx context.Context) error { <-ctx.Done(); return business }); err != business {
		t.Errorf("业务错误应该原样返回，实际 %v", err)
	}
}

// TestExpiredTransactionContext 事务结束后还拿着它的 ctx 用（漏到 goroutine 里、钩子里用了外层的 ctx）当场 panic。
// 以前注册的钩子会悄悄丢掉。
func TestExpiredTransactionContext(t *testing.T) {
	id := insertEnvelope(t, time.Now().UnixNano())
	var old context.Context
	ran := false
	if err := WithTx(t.Context(), func(ctx context.Context) error {
		old = ctx
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for name, fn := range map[string]func(){
		"AfterCommit":   func() { dbctx.AfterCommit(old, func(context.Context) { ran = true }) },
		"AfterRollback": func() { dbctx.AfterRollback(old, func(context.Context) { ran = true }) },
		"GetById":       func() { ptable.UserRedEnvelopeTable.GetById(old, id) },
		"Insert":        func() { newEnvelope(old, 1, 1) },
		"手写 SQL":        func() { dbctx.SQLTxFromCtx(old, ptable.DBName) },
	} {
		t.Run(name, func(t *testing.T) { mustPanic(t, "transaction in ctx has ended", fn) })
	}
	if ran {
		t.Error("钩子不应该执行")
	}
}

// TestHookWithOuterContext 钩子里误用外层（事务的）ctx：panic 被记进日志，后面的钩子照常执行；用钩子自己的 ctx 就能开新事务。
func TestHookWithOuterContext(t *testing.T) {
	setupTestDB(t)
	var registered, later bool
	if err := WithTx(t.Context(), func(outer context.Context) error {
		dbctx.AfterCommit(outer, func(context.Context) {
			dbctx.AfterCommit(outer, func(context.Context) {})
			registered = true
		})
		dbctx.AfterCommit(outer, func(ctx context.Context) {
			later = WithTx(ctx, func(context.Context) error { return nil }) == nil
			if err := WithTx(outer, func(context.Context) error { return nil }); !errors.Is(err, ErrNestedTransaction) {
				t.Errorf("用外层 ctx 开事务应该被拒绝，实际 %v", err)
			}
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if registered || !later {
		t.Errorf("registered=%v later=%v", registered, later)
	}
}
