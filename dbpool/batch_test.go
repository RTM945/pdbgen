package dbpool

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"pdbgen/internal/example/ptable"
)

// 普通表的 InsertAll：少花往返，其他和逐个调用一样。

// calls 返回 fn 在一次提交成功的 Procedure 里和数据库交互了几次，不含 BEGIN 和 COMMIT。
func calls(t *testing.T, uid int64, fn func(ctx context.Context)) uint64 {
	t.Helper()
	before := ReadStats().DBCalls
	if err := withUID(t.Context(), uid, func(ctx context.Context) error { fn(ctx); return nil }); err != nil {
		t.Fatal(err)
	}
	return ReadStats().DBCalls - before - 2
}

func mailIDs(mails []*ptable.Mail) []int64 {
	ids := make([]int64, len(mails))
	for i, m := range mails {
		ids[i] = m.Id()
	}
	return ids
}

func TestInsertAll(t *testing.T) {
	setupTestDB(t)
	uid := time.Now().UnixNano()
	seedMails(t, uid) // 登记清理

	for _, n := range []int{0, 1, 10, 1000} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			mails := newMails(uid, n)
			for i, m := range mails {
				m.SetParams(fmt.Sprint(n, "/", i))
			}
			want := uint64(1)
			if n == 0 {
				want = 0
			}
			if got := calls(t, uid, func(ctx context.Context) { ptable.UserMailTable.InsertAll(ctx, mails) }); got != want {
				t.Errorf("应该交互 %d 次，实际 %d", want, got)
			}
			for i, m := range mails { // 主键对应的是自己那一行
				if countMails(t, "id = $1 AND params = $2", m.Id(), fmt.Sprint(n, "/", i)) != 1 {
					t.Fatalf("第 %d 个对象的主键 %d 不对", i, m.Id())
				}
			}
		})
	}

	t.Run("插入后能查能改能删", func(t *testing.T) {
		mails := newMails(uid, 3)
		got := calls(t, uid, func(ctx context.Context) {
			ptable.UserMailTable.InsertAll(ctx, mails)
			if ptable.UserMailTable.GetById(ctx, mails[0].Id()) != mails[0] {
				t.Error("GetById 应该返回同一个对象")
			}
			if l := ptable.UserMailTable.ListByUidConfId(ctx, uid, mails[1].ConfId()); !slices.Contains(l, mails[1]) {
				t.Error("索引查询应该返回同一个对象")
			}
			mails[0].SetState(7)
			mails[1].Delete()
		})
		if got != 3 { // 插入、索引查询、flush
			t.Errorf("应该交互 3 次，实际 %d", got)
		}
		if n := countMails(t, "id = ANY($1) AND state = CASE id WHEN $2 THEN 7 ELSE 0 END", mailIDs(mails), mails[0].Id()); n != 2 {
			t.Errorf("应该改一行、删一行，剩 2 行符合，实际 %d", n)
		}
	})
}

// TestInsertAllRejects 不能插的在发 SQL 之前就报出来，其他对象还是新的。
func TestInsertAllRejects(t *testing.T) {
	setupTestDB(t)
	uid := time.Now().UnixNano()
	seedMails(t, uid)
	inserted := newMails(uid, 1)
	calls(t, uid, func(ctx context.Context) { ptable.UserMailTable.InsertAll(ctx, inserted) })

	fresh := newMails(uid, 1)[0]
	copied := *fresh
	for name, tc := range map[string]struct {
		bad  *ptable.Mail
		want string
	}{
		"nil":   {nil, "object 1 is nil"},
		"重复":    {fresh, "object 1 is listed twice"},
		"插入过的":  {inserted[0], "object 1 has already been inserted"},
		"按值拷贝的": {&copied, "this object is a copy"},
		"零值":    {&ptable.Mail{}, "this object is a copy"},
	} {
		t.Run(name, func(t *testing.T) {
			before := ReadStats().Statements
			mustPanic(t, tc.want, func() {
				_ = withUID(t.Context(), uid, func(ctx context.Context) error {
					ptable.UserMailTable.InsertAll(ctx, []*ptable.Mail{fresh, tc.bad})
					return nil
				})
			})
			if n := ReadStats().Statements - before; n != 0 {
				t.Errorf("不应该发 SQL，实际 %d 条", n)
			}
		})
	}
	mustPanic(t, "this object is a copy", func() {
		_ = withUID(t.Context(), uid, func(ctx context.Context) error { ptable.UserMailTable.Insert(ctx, &copied); return nil })
	})
	calls(t, uid, func(ctx context.Context) { ptable.UserMailTable.InsertAll(ctx, []*ptable.Mail{fresh}) })
	if fresh.Id() == 0 {
		t.Error("被拒绝过的对象应该还能插入")
	}
}

// TestInsertAllRollback 有一行失败、或者插入后业务失败，都整体回滚，对象恢复成插入前的样子，可以再插。
func TestInsertAllRollback(t *testing.T) {
	setupTestDB(t)
	uid := time.Now().UnixNano()
	t.Cleanup(func() { cleanupRedEnvelope(t, context.Background(), uid) })
	newOnes := func(actIDs ...int32) []*ptable.RedEnvelope {
		var out []*ptable.RedEnvelope
		for _, a := range actIDs {
			v := ptable.NewRedEnvelope()
			v.SetUid(uid)
			v.SetActId(a)
			out = append(out, v)
		}
		return out
	}
	rows := func() (n int) {
		if err := active.Load().pool.QueryRow(t.Context(), `SELECT count(*) FROM public.user_red_envelope WHERE uid = $1`, uid).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	bad := newOnes(1, 2, 2, 3) // (uid, act_id) 唯一
	err := withUID(t.Context(), uid, func(ctx context.Context) error {
		ptable.UserRedEnvelopeTable.InsertAll(ctx, bad)
		t.Error("失败后不应该往下走")
		return nil
	})
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != "23505" || !strings.Contains(err.Error(), "row 3 of 4") {
		t.Fatalf("应该是第 3 行的 23505，实际 %v", err)
	}

	good := []*ptable.RedEnvelope{bad[0], bad[1], bad[3]}
	if err := withUID(t.Context(), uid, func(ctx context.Context) error {
		ptable.UserRedEnvelopeTable.InsertAll(ctx, good)
		good[0].SetTotal(9)
		return errUndo
	}); !errors.Is(err, errUndo) {
		t.Fatal(err)
	}
	if n := rows(); n != 0 {
		t.Fatalf("回滚后不应该有行，实际 %d", n)
	}
	for _, v := range good {
		if v.Id() != 0 || v.Total() != 0 {
			t.Fatalf("回滚后应该恢复成插入前的样子，实际 id=%d total=%d", v.Id(), v.Total())
		}
	}
	calls(t, uid, func(ctx context.Context) { ptable.UserRedEnvelopeTable.InsertAll(ctx, good) })
	if n := rows(); n != 3 {
		t.Fatalf("恢复之后应该能再插，实际 %d 行", n)
	}

	// 业务吞掉失败也提交不了
	err = withUID(t.Context(), uid, func(ctx context.Context) error {
		catchPanic(t, func() { ptable.UserRedEnvelopeTable.InsertAll(ctx, newOnes(8, 1)) })
		return nil
	})
	if err == nil || rows() != 3 {
		t.Fatalf("插入失败的事务不应该提交，实际 err=%v，%d 行", err, rows())
	}
}
