package dbpool

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"pdbgen/dbctx"
)

// sqlTx 是一次 Procedure 占着的连接，上面开着一个事务；顺便数它和数据库交互了几次。
// 不用 pgx.Tx：pgx 的 BeginTx 不返回最后一条语句的结果，BEGIN 和 try 锁就合并不成一次往返。
//
// 事务怎么结束都要调 Commit 或 Rollback，它们把连接还回池；没能结束事务的连接会关掉，不会给下一个请求用（release）。
type sqlTx struct {
	conn  *pgxpool.Conn // 没拿到连接，或者已经还回池时是 nil
	start time.Time     // Procedure 开始的时刻（等连接之前）

	calls      int // 逻辑交互次数，见 Stats.DBCalls
	statements int // 业务的 SQL 条数，见 Stats.Statements
}

var _ dbctx.SQLTx = (*sqlTx)(nil)

// begin 从池里拿连接，在一次往返里发出 BEGIN、SET LOCAL 和拿锁的语句。
// 返回错误时事务已经回滚、连接已经还回池，返回的 sqlTx 只剩计数。没有确认拿到锁一定返回错误。
func (d *DB) begin(ctx context.Context, lock LockSpec) (*sqlTx, error) {
	t := &sqlTx{start: time.Now()}
	conn, err := d.pool.Acquire(ctx)
	if err != nil {
		return t, err
	}
	t.conn = conn
	if lock.sql == "" {
		_, err = t.control(ctx, d.beginSQL)
	} else {
		start := time.Now()
		err = t.beginLocked(ctx, d.beginSQL, lock)
		d.stats.lockTime.observe(time.Since(start))
	}
	if err != nil {
		d.rollbackSQL(ctx, t)
	}
	return t, err
}

func (t *sqlTx) beginLocked(ctx context.Context, beginSQL string, lock LockSpec) error {
	// 多条语句只能走简单协议，参数由 pgx 换成字面量。tag 是最后一条语句（拿锁）的：
	// 拿到了返回一行，try 锁没拿到时没有行（LockSpec.sql）。
	args := append([]any{pgx.QueryExecModeSimpleProtocol}, lock.args...)
	tag, err := t.control(ctx, beginSQL+"; "+lock.sql, args...)
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "55P03" {
		// 等到 lock_timeout 还没拿到：和 try 锁拿不到是同一个"忙"信号
		return fmt.Errorf("%w: %w", ErrAdvisoryLockNotAcquired, err)
	}
	if err == nil && tag.RowsAffected() != 1 {
		return ErrAdvisoryLockNotAcquired
	}
	return err
}

// control 执行事务控制语句：算一次交互，不算业务的 SQL。
func (t *sqlTx) control(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return t.call().Exec(ctx, sql, args...)
}

// call 记一次交互，返回发 SQL 用的连接。
func (t *sqlTx) call() *pgxpool.Conn {
	if t.conn == nil {
		// 连接已经是别的请求的了
		panic("pdbgen: the transaction has ended; do not keep the result of dbctx.SQLTxFromCtx")
	}
	t.calls++
	return t.conn
}

func (t *sqlTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	t.statements++
	return t.call().Exec(ctx, sql, args...)
}

func (t *sqlTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	t.statements++
	return t.call().Query(ctx, sql, args...)
}

func (t *sqlTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	t.statements++
	return t.call().QueryRow(ctx, sql, args...)
}

func (t *sqlTx) SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults {
	t.statements += b.Len()
	return t.call().SendBatch(ctx, b)
}

// errCommitNotSent 表示连接早就断了（或者还有没读完的结果），COMMIT 没有发出去。
var errCommitNotSent = errors.New("pdbgen: the connection is unusable, COMMIT was not sent")

// Commit 发 COMMIT 并把连接还回池。事务之前已经出错时 PostgreSQL 把 COMMIT 当成 ROLLBACK，返回 pgx.ErrTxCommitRollback。
func (t *sqlTx) Commit(ctx context.Context) error {
	// 发之前看连接还能不能用，不能事后看 pgconn.SafeToRetry：发出去之后连接断了，pgx 报的也是 "conn closed"，
	// 它的 SafeToRetry 同样是 true，而这时数据库可能已经提交了
	pc := t.conn.Conn().PgConn()
	unusable := pc.IsClosed() || pc.IsBusy()
	tag, err := t.control(ctx, "commit")
	t.release()
	if err != nil && unusable {
		return fmt.Errorf("%w: %w", errCommitNotSent, err)
	}
	if err == nil && tag.String() == "ROLLBACK" {
		return pgx.ErrTxCommitRollback
	}
	return err
}

// Rollback 发 ROLLBACK 并把连接还回池；连接已经还了（没拿到，或者 COMMIT 过）时什么都不做。
// ROLLBACK 失败不用管：连接会被关掉，服务端随之回滚。
func (t *sqlTx) Rollback(ctx context.Context) {
	if t.conn == nil {
		return
	}
	_, _ = t.control(ctx, "rollback")
	t.release()
}

// release 把连接还回池。没能结束事务的连接（断了、还有没读完的结果）先当场断开：只交给池的话，
// 池在后台关它，Procedure 返回之后服务端还会占着锁一小会儿。
func (t *sqlTx) release() {
	if pc := t.conn.Conn().PgConn(); pc.IsBusy() || pc.TxStatus() != 'I' {
		ctx, cancel := context.WithCancel(context.Background())
		cancel() // 不等服务端
		_ = t.conn.Conn().Close(ctx)
	}
	t.conn.Release()
	t.conn = nil
}

// countedPool 是 dbpool.Query 回调用的连接池，数它查了几次。
type countedPool struct {
	pool  *pgxpool.Pool
	calls atomic.Int64 // 回调可以开几个 goroutine 同时查，所以是 atomic
}

var _ dbctx.Querier = (*countedPool)(nil)

func (p *countedPool) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	p.calls.Add(1)
	return p.pool.Query(ctx, sql, args...)
}

func (p *countedPool) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	p.calls.Add(1)
	return p.pool.QueryRow(ctx, sql, args...)
}
