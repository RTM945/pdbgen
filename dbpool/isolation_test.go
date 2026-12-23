package dbpool

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"pdbgen/dbctx"
	"pdbgen/internal/example/ptable"
)

// 事务固定用 READ COMMITTED（buildBeginSQL），不管库、角色的默认隔离级别是什么。

var isolationLevels = []string{"read committed", "repeatable read", "serializable"}

// openIsolation 另开一个只有一条连接的句柄，连接的默认隔离级别是 level：和库、角色的默认值被改过一样，但不动库里的设置。
// pgBouncer 不接受这个连接参数，经过它时跳过；那边怎么验证见 docs/pgbouncer.md。
func openIsolation(t *testing.T, level string) *DB {
	t.Helper()
	setupTestDB(t)
	cfg := SchemaConfig(testSchema)
	u, err := url.Parse(cfg.URL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("default_transaction_isolation", level)
	u.RawQuery = strings.ReplaceAll(q.Encode(), "+", "%20") // pgx 不把 + 当空格
	cfg.URL, cfg.MaxConns, cfg.MinConns = u.String(), 1, 0
	d, err := New(t.Context(), cfg)
	if err == nil {
		t.Cleanup(d.Close)
		err = d.pool.Ping(t.Context())
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "08P01" {
		t.Skipf("连接参数被拒绝（经过 pgBouncer）: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// TestIsolationLevel 每种开事务的方式都是 READ COMMITTED；事务结束后连接还是原来那条，它自己的默认隔离级别没有变。
func TestIsolationLevel(t *testing.T) {
	for _, level := range isolationLevels {
		t.Run(level, func(t *testing.T) {
			d := openIsolation(t, level)
			show := func(name string) (v string) {
				t.Helper()
				if err := d.pool.QueryRow(t.Context(), "SHOW "+name).Scan(&v); err != nil {
					t.Fatal(err)
				}
				return v
			}
			key := time.Now().UnixNano()
			for name, lock := range map[string]LockSpec{
				"不加锁": {}, "AdvisoryLock": AdvisoryLock(key), "TryAdvisoryLock": TryAdvisoryLock(key),
				"AdvisoryLock2": AdvisoryLock2(1, int32(key)), "TryAdvisoryLock2": TryAdvisoryLock2(1, int32(key)),
			} {
				var got string
				if err := d.Procedure(t.Context(), ProcedureOptions{Lock: lock}, func(ctx context.Context) error {
					return dbctx.SQLTxFromCtx(ctx, ptable.DBName).QueryRow(ctx, "SHOW transaction_isolation").Scan(&got)
				}); err != nil || got != "read committed" {
					t.Errorf("%s: 事务的隔离级别是 %q，%v", name, got, err)
				}
				if a, b := show("transaction_isolation"), show("default_transaction_isolation"); a != level || b != level {
					t.Errorf("%s: 事务结束后连接的默认隔离级别变成了 %q / %q", name, a, b)
				}
			}
			if n := d.pool.Stat().NewConnsCount(); n != 1 {
				t.Errorf("应该一直用同一条连接，实际开了 %d 条", n)
			}
		})
	}
}

// waitBlocked 等到有连接在排队等 key 这把 bigint 锁，返回它的后端 PID，最多等 5 秒。q 不能是正在排队的那个池：
// 池里只有一条连接时，查询自己也拿不到连接。
func waitBlocked(ctx context.Context, q dbctx.Querier, key int64) (pid int32, err error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		err := q.QueryRow(ctx, `SELECT pid FROM pg_locks WHERE locktype = 'advisory' AND NOT granted AND objsubid = 1
			AND classid::bigint = (($1::bigint >> 32) & 4294967295) AND objid::bigint = ($1::bigint & 4294967295)`, key).Scan(&pid)
		if err == nil {
			return pid, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return 0, fmt.Errorf("find who is waiting for lock %d: %w", key, err)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestLockWaitReadsCommitted 两个请求同时给一个玩家发同一封邮件，没有才插。后一个等到锁之后必须看到前一个插的行，
// 不然就发两次。隔离级别是 REPEATABLE READ 时会看不到：快照在执行加锁那条语句时就定了，那时前一个还没提交。
func TestLockWaitReadsCommitted(t *testing.T) {
	for _, level := range isolationLevels {
		t.Run(level, func(t *testing.T) {
			first, second := openIsolation(t, level), openIsolation(t, level)
			uid := time.Now().UnixNano()
			defer func() {
				if _, err := active.Load().pool.Exec(context.Background(), `DELETE FROM public.user_mail WHERE uid = $1`, uid); err != nil {
					t.Error(err)
				}
			}()
			lock := ProcedureOptions{Lock: AdvisoryLock(uid)}
			receive := func(ctx context.Context) int {
				found := ptable.UserMailTable.ListByUidConfIds(ctx, uid, []int32{1000})
				if len(found) == 0 {
					ptable.UserMailTable.InsertAll(ctx, newMails(uid, 1))
				}
				return len(found)
			}

			var wg sync.WaitGroup
			var foundA, foundB int
			var errB error
			errA := first.Procedure(t.Context(), lock, func(ctx context.Context) error {
				foundA = receive(ctx)
				wg.Go(func() {
					errB = second.Procedure(t.Context(), lock, func(ctx context.Context) error { foundB = receive(ctx); return nil })
				})
				_, err := waitBlocked(t.Context(), active.Load().pool, uid) // 确认后一个在等锁了才提交
				return err
			})
			wg.Wait()
			if rows := countMails(t, "uid = $1", uid); errA != nil || errB != nil || foundA != 0 || foundB != 1 || rows != 1 {
				t.Errorf("前一个查到 %d 行（%v），后一个查到 %d 行（%v），库里 %d 行；期望 0、1、1", foundA, errA, foundB, errB, rows)
			}
		})
	}
}
