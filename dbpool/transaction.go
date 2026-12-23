package dbpool

import (
	"context"
	"fmt"
	"runtime/debug"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"pdbgen/dbctx"
)

// recordKey 是一条缓存记录的身份：表名 + 主键。
type recordKey struct {
	table string
	id    int64
}

// transaction 实现 dbctx.Transaction：一次 Procedure 的工作集。
type transaction struct {
	tx     dbctx.SQLTx
	dbName string    // Config.Name
	start  time.Time // Procedure 开始的时刻（等连接之前），Stats.ProcedureTime 从这里算

	// 持有的 bigint 咨询锁（ProcedureOptions.Lock）：声明了 lock 的表，只有这把锁保护的行可以改
	lockKey int64
	locked  bool

	items         []dbctx.Flusher             // 登记顺序，也是 flush 顺序
	snapshots     map[dbctx.Flusher]snapshot  // 回滚时恢复成的样子
	cachedRecords map[recordKey]dbctx.Flusher // 身份表：同一行在事务里只有一个对象
	ended         bool                        // 事务已经结束，见 Ended
	conflict      error                       // 遇到过的 ErrRowChanged：业务 recover 了它也不能提交

	afterCommit   []func(context.Context)
	afterRollback []func(context.Context)
}

// snapshot 是一条记录的整条快照：查出来的行是最后一次从库里读到的值，Insert 的对象是插入前的样子。
type snapshot struct {
	state    dbctx.RecordState
	inserted bool
}

var _ dbctx.Transaction = (*transaction)(nil)

func newTransaction(tx dbctx.SQLTx) *transaction {
	return &transaction{
		tx:            tx,
		snapshots:     make(map[dbctx.Flusher]snapshot),
		cachedRecords: make(map[recordKey]dbctx.Flusher),
	}
}

func (t *transaction) SQLTx() dbctx.SQLTx { return t.tx }

func (t *transaction) DBName() string { return t.dbName }

func (t *transaction) GetCachedRecord(table string, id int64) (dbctx.Flusher, bool) {
	rec, ok := t.cachedRecords[recordKey{table, id}]
	return rec, ok
}

// AddCachedRecord 见 dbctx.Transaction。第一次见到的对象拍快照、进 flush 列表。
// Insert 会登记两次：主键回填前（只拍快照，回滚时恢复成插入前的样子）和回填后（进身份表）。
func (t *transaction) AddCachedRecord(obj dbctx.Flusher) (dbctx.Flusher, error) {
	if id := obj.Identity(); id != 0 {
		key := recordKey{obj.TableName(), id}
		if rec, ok := t.cachedRecords[key]; ok {
			err := t.refresh(rec, obj)
			if err != nil {
				t.conflict = err
			}
			return rec, err
		}
		t.cachedRecords[key] = obj
	}
	if _, ok := t.snapshots[obj]; !ok {
		// 第一次登记时主键还是 0 的是 Insert 的对象：它是本事务新建的行，没有别的写者。
		inserted := obj.Identity() == 0
		t.snapshots[obj] = snapshot{obj.SnapshotState(), inserted}
		t.items = append(t.items, obj)
		if !inserted {
			t.markForeign(obj)
		}
	}
	return obj, nil
}

// refresh 处理同一行又查出来一次：fresh 和 rec 上次读到的值不一样，说明中间有别的写者（READ COMMITTED 下
// 每条语句都读最新提交的值）或者本事务手写的 SQL 改过它。rec 没改过就换成新值；改过就返回 ErrRowChanged：
// 它的修改是按旧值算的，写回去会盖掉别人的。标记了删除的行反正要删，不用管。
//
// 本事务插入的行别人看不到，和内存里不一样只会是触发器、手写 SQL 改的：没改过就换成库里的值，
// 改过的不比较（没有留插入时的值）。回滚时仍然恢复成插入前的样子，所以不换快照。
func (t *transaction) refresh(rec, fresh dbctx.Flusher) error {
	state := fresh.SnapshotState()
	old := t.snapshots[rec]
	if rec.IsDeleted() || old.state == state {
		return nil
	}
	if old.inserted {
		if rec.DirtyColumns() == 0 {
			rec.RestoreState(state)
		}
		return nil
	}
	if rec.DirtyColumns() != 0 {
		return fmt.Errorf("%w: %s id=%d", ErrRowChanged, rec.TableName(), rec.Identity())
	}
	rec.RestoreState(state)
	t.snapshots[rec] = snapshot{state: state}
	t.markForeign(rec)
	return nil
}

// markForeign 把归一把锁保护、本事务又没持有那把锁的行标记成只读。
func (t *transaction) markForeign(obj dbctx.Flusher) {
	if o, ok := obj.(dbctx.Owned); ok {
		if _, key := o.LockKey(); !t.holds(key) {
			o.MarkForeign()
		}
	}
}

// holds 报告事务是否持有 key 这把 bigint 咨询锁。
func (t *transaction) holds(key int64) bool {
	return t.locked && t.lockKey == key
}

func (t *transaction) Records() []dbctx.Flusher { return t.items }

func (t *transaction) AfterCommit(fn func(context.Context)) {
	t.afterCommit = append(t.afterCommit, fn)
}

func (t *transaction) AfterRollback(fn func(context.Context)) {
	t.afterRollback = append(t.afterRollback, fn)
}

// flush 把所有待写入的记录合并成一个 Batch 一次往返发出，按登记顺序回调 FlushDone。
func (t *transaction) flush(ctx context.Context) error {
	batch := &pgx.Batch{}
	var pending []dbctx.Flusher
	for _, obj := range t.items {
		if query, args := obj.FlushStmt(); query != "" {
			batch.Queue(query, args...)
			pending = append(pending, obj)
		}
	}
	if len(pending) == 0 {
		return nil
	}

	br := t.tx.SendBatch(ctx, batch)
	var err error
	for _, obj := range pending {
		var tag pgconn.CommandTag
		if tag, err = br.Exec(); err != nil {
			break
		}
		if tag.RowsAffected() == 0 {
			err = fmt.Errorf("%w: %s id=%d", ErrRowNotFound, obj.TableName(), obj.Identity())
			break
		}
		obj.FlushDone()
	}
	if closeErr := br.Close(); err == nil {
		err = closeErr
	}
	return err
}

// Ended 见 dbctx.Transaction。普通字段：正确的用法只有一个 goroutine 访问，漏到别的 goroutine 里时 -race 能报出来。
func (t *transaction) Ended() bool { return t.ended }

// rollback 把登记过的记录恢复成快照（查出来的行是最后读到的值，Insert 过的对象回到插入前），然后结束工作集。
func (t *transaction) rollback() {
	for obj, s := range t.snapshots {
		obj.RestoreState(s.state)
	}
	t.end()
}

// end 结束工作集：登记过的记录全部脱离事务（之后再改会 panic），并释放对它们的引用。
func (t *transaction) end() {
	for _, obj := range t.items {
		obj.Detach()
	}
	t.items, t.snapshots, t.cachedRecords = nil, nil, nil
	t.ended = true
}

// runHooks 按注册顺序执行钩子。单个钩子 panic 只记日志，不影响后续钩子，
// 也不会把已经提交的事务变成失败。返回 panic 的个数。
func runHooks(ctx context.Context, kind string, hooks []func(context.Context)) (panics uint64) {
	for i, fn := range hooks {
		func() {
			defer func() {
				if r := recover(); r != nil {
					panics++
					log().ErrorContext(ctx, "pdbgen: "+kind+" hook panic", "index", i, "panic", r, "stack", string(debug.Stack()))
				}
			}()
			fn(ctx)
		}()
	}
	return panics
}
