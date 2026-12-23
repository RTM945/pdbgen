package dbctx

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/bits"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Querier 是查询需要的最小接口：事务外是连接池，事务里是 SQLTx。
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// SQLTx 是数据库事务，只负责执行 SQL；提交和回滚由 dbpool.Procedure 负责。
type SQLTx interface {
	Querier
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults
}

// Scanner 是 pgx.Row 和 pgx.Rows 的公共部分，生成代码的 scan 函数共用它。
type Scanner interface {
	Scan(dest ...any) error
}

// ErrZeroID：查到或者插入了主键是 0 的行。0 表示"还没插入的新对象"，当成正常的行会绕过身份表和锁的核对，
// 所以结束当前的 Procedure / Query。这样的行只能是绕过自增写进去的（COPY、OVERRIDING SYSTEM VALUE、触发器），要人工改掉主键。
var ErrZeroID = errors.New("the row has primary key 0, which is reserved for objects that are not inserted yet; change its id in the database")

// RecordState 是生成代码的整条实体快照，运行时只负责保存和回传。
type RecordState any

// Flusher 是生成的实体。Transaction 收集它们，提交前把修改合并成一个 Batch 落库。
type Flusher interface {
	// TableName 和 Identity 给出一行的身份；Identity 为 0 表示还没 Insert（数据库里不能有主键是 0 的行，见 ErrZeroID）。
	TableName() string
	Identity() int64

	// FlushStmt 返回待执行的 UPDATE（只含脏列）或 DELETE，没有修改时返回空串；
	// FlushDone 在这条语句执行成功后调用。
	FlushStmt() (query string, args []any)
	FlushDone()

	// DirtyColumns 返回改过、还没落库的列（位掩码），CheckPredicate 用它判断查询条件是否失效。
	DirtyColumns() uint64

	// IsDeleted 报告这一行是否在本事务里标记了删除；查询会把它当作不存在。
	IsDeleted() bool

	// SnapshotState / RestoreState 保存、恢复整条实体，事务失败时用。
	SnapshotState() RecordState
	RestoreState(state RecordState)

	// Detach 把已加载的实体标记为脱离事务，之后 SetXxx / Delete 会 panic。
	Detach()
}

// Owned 是 pdb.xml 里声明了 lock 的表生成的实体：每一行由 key 等于 lock 列的值的 bigint 咨询锁保护。
// 事务登记从库里查出来的行时，没有持有这把锁就调用 MarkForeign，这一行在本事务里只读：
// 不持锁去改，和持锁的请求并发时，后提交的 UPDATE 会用绝对值覆盖先提交的（丢更新）。
type Owned interface {
	Flusher

	// LockKey 返回 lock 列的名字和这一行的值，也就是保护这一行的那把锁的 key。
	LockKey() (column string, key int64)

	// MarkForeign 标记这一行不受当前事务持有的锁保护：之后 SetXxx / Delete 会 panic（PanicForeign）。
	MarkForeign()
}

// Transaction 是一次业务事务的工作集：SQL 事务、身份表、提交/回滚后任务。
// 由 dbpool.Procedure 创建并放进 ctx，Procedure 结束即失效。
type Transaction interface {
	SQLTx() SQLTx

	// DBName 是事务开在哪个库上（dbpool.Config.Name，即 pdb.xml 的 name），SQLTxFromCtx 用它检查连没连错库。
	DBName() string

	// GetCachedRecord 返回事务里已经缓存的记录（xdb: getCachedTRecord）。
	GetCachedRecord(table string, id int64) (Flusher, bool)

	// AddCachedRecord 把记录登记进事务并返回规范记录：同一行已经有记录时返回已有的
	// （xdb: addCachedTRecord）。obj 是刚查出来的行：和上次读到的不一样时，已有的记录没改过就换成新值，
	// 改过就返回错误。
	AddCachedRecord(obj Flusher) (Flusher, error)

	// Records 按登记顺序返回事务里的记录。
	Records() []Flusher

	AfterCommit(fn func(context.Context))
	AfterRollback(fn func(context.Context))

	// Ended 报告事务是否已经结束（提交、回滚、结果不确定），结束后带着它的 ctx 不能再用。
	Ended() bool
}

type transactionKey struct{}
type querierKey struct{}

func WithTransaction(ctx context.Context, txn Transaction) context.Context {
	return context.WithValue(ctx, transactionKey{}, txn)
}

// TransactionFromCtxOptional 返回 ctx 里的事务。事务已经结束时 panic：ctx 漏到了 Procedure 外面
// （goroutine、钩子里用了外层的 ctx），这时登记的修改、注册的钩子都不会再生效。
func TransactionFromCtxOptional(ctx context.Context) (Transaction, bool) {
	txn, ok := ctx.Value(transactionKey{}).(Transaction)
	if ok && txn.Ended() {
		panic("pdbgen: the transaction in ctx has ended; do not use the ctx of a Procedure after it returns, " +
			"in a goroutine that outlives it, or in a hook (use the ctx passed to the hook)")
	}
	return txn, ok
}

// InTransaction 报告 ctx 是否带着事务，包括已经结束的。
func InTransaction(ctx context.Context) bool {
	_, ok := ctx.Value(transactionKey{}).(Transaction)
	return ok
}

func mustTransaction(ctx context.Context, what string) Transaction {
	txn, ok := TransactionFromCtxOptional(ctx)
	if !ok {
		panic("pdbgen: " + what + " can only be called inside dbpool.Procedure")
	}
	return txn
}

// SQLTxFromCtx 返回 ctx 里的 SQL 事务，不在事务里时 panic。
// GetByXxx / ListByXxx / GetAll / Insert 都经过这里，db 是表所在的库（生成包里的 DBName）：
// 事务开在别的库上时 panic，否则这条 SQL 会在那个库上执行，到运行时才报"表不存在"，或者读写到同名的表。
func SQLTxFromCtx(ctx context.Context, db string) SQLTx {
	txn := mustTransaction(ctx, "GetByXxx / ListByXxx / GetAll / Insert")
	if txn.DBName() != db {
		panicWrongDB("transaction", txn.DBName(), db)
	}
	return txn.SQLTx()
}

// querier 是 dbpool.Query 放进 ctx 的连接池和它连的库。
type querier struct {
	db string
	q  Querier
}

func WithQuerier(ctx context.Context, db string, q Querier) context.Context {
	return context.WithValue(ctx, querierKey{}, querier{db: db, q: q})
}

// ReaderFromCtx 返回只读查询用的连接，GetByXxx / ListByXxx / GetAll 和手写的只读查询都经过这里：
// 在事务里是本事务（读得到本事务还没提交的修改），在 dbpool.Query 里是连接池，所以同一个方法两边都能调。
// 查出来的行能不能改看 ctx：事务里的登记进事务，Query 里的脱离事务（GetOrAddCachedRecord）。
// 写操作（Insert、手写的 UPDATE / FOR UPDATE / Exec）只能在事务里，用 SQLTxFromCtx。db 的检查同 SQLTxFromCtx。
func ReaderFromCtx(ctx context.Context, db string) Querier {
	if txn, ok := TransactionFromCtxOptional(ctx); ok {
		if txn.DBName() != db {
			panicWrongDB("transaction", txn.DBName(), db)
		}
		return txn.SQLTx()
	}
	q, ok := ctx.Value(querierKey{}).(querier)
	if !ok {
		panic("pdbgen: queries can only be called inside dbpool.Procedure or dbpool.Query")
	}
	if q.db != db {
		panicWrongDB("query", q.db, db)
	}
	return q.q
}

func panicWrongDB(what, opened, want string) {
	panic(fmt.Sprintf("pdbgen: the %s in ctx is on database %q, but the table is in database %q; start it from the dbpool.DB of that database", what, opened, want))
}

// AfterCommit 注册 COMMIT 明确成功后执行的任务（发包、RPC、事件等外部副作用）。
// 只能在事务里调用：在没有提交点的地方注册"提交后"任务，一般是 ctx 传错了。
//
// 钩子同步执行、按注册顺序；拿到的 ctx 保留调用方的值，但不带事务，也不带取消/超时。
func AfterCommit(ctx context.Context, fn func(context.Context)) {
	mustTransaction(ctx, "dbctx.AfterCommit").AfterCommit(fn)
}

// AfterRollback 注册事务回滚后执行的任务（失败通知），只能在事务里调用。
// 执行时内存对象已经恢复到进事务时的样子。
func AfterRollback(ctx context.Context, fn func(context.Context)) {
	mustTransaction(ctx, "dbctx.AfterRollback").AfterRollback(fn)
}

// GetCachedRecordAs 是生成的 GetById 的缓存优先查询：事务里已经有这一行就直接返回，
// 不发 SELECT；本事务标记了删除时返回零值和 true。非事务或未命中返回 false。
func GetCachedRecordAs[T Flusher](ctx context.Context, table string, id int64) (T, bool) {
	var zero T
	txn, ok := TransactionFromCtxOptional(ctx)
	if !ok {
		return zero, false
	}
	rec, ok := txn.GetCachedRecord(table, id)
	if !ok {
		return zero, false
	}
	if rec.IsDeleted() {
		return zero, true
	}
	return rec.(T), true
}

// GetOrAddCachedRecord 把 obj 交给当前事务，返回这一行在事务里的规范记录：
// 同一行已经有记录时丢弃 obj、返回已有的（库里的值变了见 Transaction.AddCachedRecord，出错时结束当前的 Procedure）。
// 不在事务里时把 obj 标记为脱离事务——事务外查出来的实体改了也不会落库，误改直接 panic。
func GetOrAddCachedRecord[T Flusher](ctx context.Context, obj T) T {
	if txn, ok := TransactionFromCtxOptional(ctx); ok {
		rec, err := txn.AddCachedRecord(obj)
		if err != nil {
			panic(&abort{err})
		}
		return rec.(T)
	}
	obj.Detach()
	return obj
}

// abort 是生成代码把 SQL 错误（连接断开、超时、约束冲突……）送到事务边界的方式：
// dbpool.Procedure / dbpool.Query 接住它，回滚后把里面的 error 当返回值交给调用方。
// 业务代码里不用逐个检查 SQL 错误，调用方也拿得到 error（errors.Is / errors.As 照常可用）。
// 误用（脱离事务、事务外调用、改了条件列再查）不是 abort，照旧 panic。
type abort struct{ err error }

func (a *abort) Error() string { return a.err.Error() }
func (a *abort) Unwrap() error { return a.err }

// AbortError 返回 recover 到的 r 里的 SQL 错误；r 不是 abort（业务 panic、误用、nil）时返回 nil。
// 只给 dbpool 的事务边界用。
func AbortError(r any) error {
	if a, ok := r.(*abort); ok {
		return a.err
	}
	return nil
}

// fail 以 err 结束当前的 Procedure / Query，错误里带上出错的语句（缩写，见 summary）。
func fail(query string, err error) {
	panic(&abort{fmt.Errorf("pdbgen: %s: %w", summary(query), err)})
}

// summary 把生成的语句缩成错误信息里看得懂的样子：SELECT 的列清单换成 ...，INSERT 只留表名。
func summary(query string) string {
	if rest, ok := strings.CutPrefix(query, "SELECT "); ok {
		if _, from, ok := strings.Cut(rest, " FROM "); ok {
			return "SELECT ... FROM " + from
		}
	}
	if head, _, ok := strings.Cut(query, " ("); ok && strings.HasPrefix(head, "INSERT INTO ") {
		return head
	}
	return query
}

// QueryOne 是单行查询的公共实现：查不到返回零值；查到的行解析成事务里的规范记录，
// 本事务标记了删除的行当作查不到。SQL 出错时结束当前的 Procedure / Query（见 abort）。
func QueryOne[T Flusher](ctx context.Context, q Querier, query string, scan func(Scanner) (T, error), args ...any) T {
	var zero T
	obj, err := scan(q.QueryRow(ctx, query, args...))
	if errors.Is(err, pgx.ErrNoRows) {
		return zero
	}
	if err != nil {
		fail(query, err)
	}
	if obj = GetOrAddCachedRecord(ctx, obj); obj.IsDeleted() {
		return zero
	}
	return obj
}

// QueryList 是列表查询的公共实现，规则同 QueryOne。
func QueryList[T Flusher](ctx context.Context, q Querier, query string, scan func(Scanner) (T, error), args ...any) []T {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		fail(query, err)
	}
	defer rows.Close()

	var result []T
	for rows.Next() {
		obj, err := scan(rows)
		if err != nil {
			fail(query, err)
		}
		if obj = GetOrAddCachedRecord(ctx, obj); !obj.IsDeleted() {
			result = append(result, obj)
		}
	}
	if err := rows.Err(); err != nil {
		fail(query, err)
	}
	return result
}

// QueryByIDs 按一组主键查，按主键从小到大返回；ids 里重复的只算一个，没有的、本事务里删除了的不在结果里。
// 和 GetById 一样先查身份表，只有本事务还没读过的才发 SQL（query 的 $1 是主键数组）。
func QueryByIDs[T Flusher](ctx context.Context, q Querier, table, query string, scan func(Scanner) (T, error), ids []int64) []T {
	var result []T
	missing := slices.Compact(slices.Sorted(slices.Values(ids)))
	if txn, ok := TransactionFromCtxOptional(ctx); ok {
		missing = slices.DeleteFunc(missing, func(id int64) bool {
			rec, ok := txn.GetCachedRecord(table, id)
			if ok && !rec.IsDeleted() {
				result = append(result, rec.(T))
			}
			return ok
		})
	}
	if len(missing) > 0 {
		result = append(result, QueryList(ctx, q, query, scan, missing)...)
	}
	slices.SortFunc(result, func(a, b T) int { return cmp.Compare(a.Identity(), b.Identity()) })
	return result
}

// InsertReturning 执行生成代码的 INSERT ... RETURNING <主键>，把主键写进 id。
// SQL 出错（比如撞了唯一索引）时结束当前的 Procedure（见 abort）。
func InsertReturning(ctx context.Context, tx SQLTx, query string, id *int64, args ...any) {
	err := tx.QueryRow(ctx, query, args...).Scan(id)
	if err == nil && *id == 0 {
		err = ErrZeroID
	}
	if err != nil {
		fail(query, err)
	}
}

// InsertAllReturning 在一次往返里逐行执行 query（INSERT ... RETURNING 主键），返回每一行的主键，顺序和 rows 一样。
// 有一行失败整个事务就失败。rows 是空的时候不访问数据库。
func InsertAllReturning(ctx context.Context, tx SQLTx, query string, rows [][]any) []int64 {
	if len(rows) == 0 {
		return nil
	}
	batch := &pgx.Batch{}
	for _, args := range rows {
		batch.Queue(query, args...)
	}
	br := tx.SendBatch(ctx, batch)
	ids := make([]int64, len(rows))
	for i := range ids {
		err := br.QueryRow().Scan(&ids[i])
		if err == nil && ids[i] == 0 {
			err = ErrZeroID
		}
		if err != nil {
			_ = br.Close()
			fail(query, fmt.Errorf("row %d of %d: %w", i+1, len(rows), err))
		}
	}
	if err := br.Close(); err != nil {
		fail(query, err)
	}
	return ids
}

// PanicNotNew 报告 InsertAll 的第 i 个对象（从 0 数）不能插入。
func PanicNotNew(table string, i int, reason string) {
	panic(fmt.Sprintf("pdbgen: %s: InsertAll: object %d %s; nothing was inserted", table, i, reason))
}

// CheckPredicate 是事务里条件查询的守卫：table 表有记录在 columns 这些列上改了、还没落库时 panic。
// 修改要到提交前才统一落库，SELECT 按库里的旧值过滤，结果会多出或漏掉这些行——
// 所以同一事务里，用作查询条件的列必须先查后改。按主键查不受影响（主键不能改）。
func CheckPredicate(ctx context.Context, table string, columns uint64) {
	txn, ok := TransactionFromCtxOptional(ctx)
	if !ok {
		return
	}
	for _, rec := range txn.Records() {
		if rec.TableName() == table && rec.DirtyColumns()&columns != 0 {
			panic(fmt.Sprintf(
				"pdbgen: %s id=%d has unsaved changes to columns used by this query of %s; "+
					"the database still has the old values, so the result could be wrong. Run the query before the change",
				table, rec.Identity(), table,
			))
		}
	}
}

// PanicDetached 是生成代码 SetXxx / Delete 的守卫，实体已经脱离事务时调用。
func PanicDetached(rec Flusher) {
	panic(fmt.Sprintf(
		"pdbgen: %s id=%d is not in a transaction (it was read outside one, or its transaction has ended), so changes would not be saved. "+
			"Read it again with GetByXxx inside dbpool.Procedure, then change it",
		rec.TableName(), rec.Identity(),
	))
}

// PanicDeleted 是生成代码 SetXxx 的守卫：实体标记了删除，改了也不会落库。
func PanicDeleted(rec Flusher) {
	panic(fmt.Sprintf("pdbgen: %s id=%d has been deleted, so changes would not be saved", rec.TableName(), rec.Identity()))
}

// PanicCopied 是生成代码 SetXxx / Delete 的守卫：对象是按值拷贝出来的。事务只认原来那个指针，改副本不会落库。
func PanicCopied(rec Flusher) {
	panic(fmt.Sprintf(
		"pdbgen: %s id=%d: this object is a copy (or was not created by NewXxx), so changes would not be saved. Use the pointer that the query or NewXxx returned",
		rec.TableName(), rec.Identity(),
	))
}

// PanicForeign 是生成代码 SetXxx / Delete 的守卫：这一行由一把当前事务没有持有的锁保护（见 Owned）。
func PanicForeign(rec Owned) {
	col, key := rec.LockKey()
	panic(fmt.Sprintf(
		"pdbgen: %s id=%d is protected by the lock %s=%d, but this transaction does not hold that lock. "+
			"Changing the row could overwrite an update made by the lock holder. "+
			"Change it in a Procedure that holds the lock: ProcedureOptions{Lock: dbpool.AdvisoryLock(%d)}",
		rec.TableName(), rec.Identity(), col, key, key,
	))
}

// UpdateStmt 拼只含脏列的 UPDATE，供生成代码的 FlushStmt 使用。
// columns[i] / values[i] 是第 i 个可更新列（已加引号），dirty 的第 i 位表示它改过；主键是最后一个参数。
func UpdateStmt(table, pkColumn string, pk int64, columns []string, dirty uint64, values ...any) (string, []any) {
	var sb strings.Builder
	args := make([]any, 0, bits.OnesCount64(dirty)+1)
	sb.WriteString("UPDATE " + table + " SET ")
	for i, col := range columns {
		if dirty&(1<<i) == 0 {
			continue
		}
		if len(args) > 0 {
			sb.WriteString(", ")
		}
		args = append(args, values[i])
		sb.WriteString(col + " = $" + strconv.Itoa(len(args)))
	}
	args = append(args, pk)
	sb.WriteString(" WHERE " + pkColumn + " = $" + strconv.Itoa(len(args)))
	return sb.String(), args
}
