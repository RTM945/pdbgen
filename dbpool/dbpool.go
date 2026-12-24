package dbpool

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"pdbgen/dbctx"
	"pdbgen/readxml"
)

var (
	ErrAdvisoryLockNotAcquired = errors.New("advisory lock not acquired")

	// ErrNestedTransaction：ctx 里已经有事务时又开事务。嵌套事务会从池里另拿一条连接：
	// 同一把锁自己等自己、同一行在两个事务里各有一个对象互相覆盖、并发高时连接池互等。
	ErrNestedTransaction = errors.New("dbpool: nested transaction: ctx already carries a transaction")

	// ErrRowNotFound：提交前 flush 的 UPDATE / DELETE 没有命中任何行，这一行已经不在了。
	ErrRowNotFound = errors.New("dbpool: row not found at flush")

	// ErrRowChanged：事务里再次查到一行，库里的值和之前读到的不一样，而这一行在本事务里已经改过。
	// 接着写会盖掉别人的修改，所以整个事务回滚。持有锁改的行别人改不了，只有 lock="none" 的表和绕过锁的手写 SQL 会遇到。
	ErrRowChanged = errors.New("dbpool: row was changed by another transaction (or by handwritten SQL in this one) after it was read and modified here")

	// ErrNotOpen：还没有 Open / Init（或者已经 Close）就开事务、查询。
	ErrNotOpen = errors.New("dbpool: not open: call dbpool.Open or dbpool.Init first")

	// ErrAlreadyOpen：已经打开时又 Open / Init。包级函数用的默认句柄同一时刻只有一个，别的库用 New 开自己的句柄。
	ErrAlreadyOpen = errors.New("dbpool: already open")

	// ErrInTransaction：在事务里调用 Query。Query 从池里另取连接，读不到本事务改过的数据。
	ErrInTransaction = errors.New("dbpool: Query called inside a transaction: read with GetByXxx / ListByXxx / GetAll instead")

	// ErrTimeout：超过了 Procedure / Query 的客户端预算（Config.TransactionTimeout、ProcedureOptions.Timeout）。
	// 这样的错误同时满足 errors.Is(err, context.DeadlineExceeded)；调用方自己的 ctx 到期或被取消时不带它。
	ErrTimeout = errors.New("dbpool: transaction budget exceeded")

	// ErrCommitUnknown：COMMIT 发出去了，但没等到结果（连接断了，或者超过了 Config.CommitTimeout），
	// 可能提交了也可能没有。内存对象不回滚，两种钩子都不执行；调用方应丢弃这批对象，必要时按业务核对。
	ErrCommitUnknown = errors.New("dbpool: commit outcome unknown")
)

// Config 是连接池和事务的运行时参数。零值（和负数）的字段用默认值：连接池的各项沿用 pgx 的默认值
// （URL 里的 pool_max_conns 等参数照常生效），超时为 0 表示不设。pdb.xml 里的写法见 SchemaConfig。
type Config struct {
	URL string // PostgreSQL 连接串

	// Name 是这个库的名字（pdb.xml 的 name），开出来的事务、查询都带着它；
	// 生成的代码按自己包里的 DBName 取事务，对不上时 panic（见 dbctx.SQLTxFromCtx）。
	Name string

	MaxConns          int32
	MinConns          int32
	MaxConnLifetime   time.Duration
	MaxConnIdleTime   time.Duration
	HealthCheckPeriod time.Duration

	// AppName 是连接的 application_name，在 pg_stat_activity 里区分是哪个服务。
	AppName string

	// 拼进每个事务的 BEGIN（SET LOCAL），加不加锁的事务都生效，见 docs/design.md 第 3 节。
	// 这三项和 ServerTransactionTimeout 按毫秒向上取整后下发，最多 2147483647ms（PostgreSQL 的上限），超过时 Open 报错。
	StatementTimeout                time.Duration
	IdleInTransactionSessionTimeout time.Duration
	LockTimeout                     time.Duration

	// TransactionTimeout 是一次 Procedure（BEGIN 到 COMMIT 之前）或一次 Query 回调的客户端预算，
	// 超过时返回 ErrTimeout。statement_timeout 只管单条语句，很多条语句加起来慢它拦不住。
	TransactionTimeout time.Duration

	// ServerTransactionTimeout 是拼进 BEGIN 的服务端 transaction_timeout（PG 17+），客户端预算到期后
	// 取消请求没送到时，管住服务端还在跑的事务；超时时服务端断开整个会话。0 不下发，PG 17 之前的库必须是 0。
	// 配了就必须大于 TransactionTimeout，保证调用方先拿到 ErrTimeout。
	ServerTransactionTimeout time.Duration

	// CommitTimeout 是等 COMMIT / ROLLBACK 结果的上限，默认 30s。COMMIT 等不到结果按 ErrCommitUnknown 处理。
	CommitTimeout time.Duration

	// ShowSQL 把每条语句（参数换成字面量）记一条 Info 日志，落点见 SetLogger。调试用：日志里会有玩家的数据。
	ShowSQL bool

	// SlowSQL 大于 0 时，执行时间达到它的语句记一条 Warn，失败的语句记一条 Error，不需要打开 ShowSQL。
	// 没打开 ShowSQL 时只记 SQL 模板（$1），不带参数。耗时达到它的 Procedure / Query 也各记一条 Warn，
	// 带上和数据库交互的次数：每条都不慢、只是次数太多的，要看这一条。
	SlowSQL time.Duration
}

const defaultCommitTimeout = 30 * time.Second

// SchemaConfig 取出 pdb.xml 根元素上的运行时参数。没写的属性是 0，表示用默认值（见 Config）。
func SchemaConfig(s *readxml.Schema) Config {
	return Config{
		URL:                             s.URL,
		Name:                            s.Name,
		MaxConns:                        s.PoolMaxConns,
		MinConns:                        s.PoolMinConns,
		MaxConnLifetime:                 s.PoolMaxConnLifetime,
		MaxConnIdleTime:                 s.PoolMaxConnIdleTime,
		HealthCheckPeriod:               s.PoolHealthCheckPeriod,
		AppName:                         s.AppName,
		StatementTimeout:                s.StatementTimeout,
		IdleInTransactionSessionTimeout: s.IdleInTransactionSessionTimeout,
		LockTimeout:                     s.LockTimeout,
		TransactionTimeout:              s.TransactionTimeout,
		ServerTransactionTimeout:        s.ServerTransactionTimeout,
		CommitTimeout:                   s.CommitTimeout,
		ShowSQL:                         s.ShowSQL,
		SlowSQL:                         s.SlowSQL,
	}
}

// poolConfig 把 Config 叠到 URL 解析出来的 pgx 配置上：只覆盖大于 0 的字段。
func (c Config) poolConfig() (*pgxpool.Config, error) {
	if c.ServerTransactionTimeout > 0 && c.TransactionTimeout > 0 && c.ServerTransactionTimeout <= c.TransactionTimeout {
		return nil, fmt.Errorf("dbpool: ServerTransactionTimeout %v must be greater than TransactionTimeout %v",
			c.ServerTransactionTimeout, c.TransactionTimeout)
	}

	for _, t := range []struct {
		name string
		d    time.Duration
	}{
		{"StatementTimeout", c.StatementTimeout},
		{"IdleInTransactionSessionTimeout", c.IdleInTransactionSessionTimeout},
		{"LockTimeout", c.LockTimeout},
		{"ServerTransactionTimeout", c.ServerTransactionTimeout},
	} {
		if ceilMillis(t.d) > maxServerTimeoutMillis {
			return nil, fmt.Errorf("dbpool: %s %v is over the PostgreSQL limit of %dms", t.name, t.d, maxServerTimeoutMillis)
		}
	}

	pc, err := pgxpool.ParseConfig(c.URL)
	if err != nil {
		return nil, err
	}
	if c.MaxConns > 0 {
		pc.MaxConns = c.MaxConns
	}
	if c.MinConns > 0 {
		pc.MinConns = c.MinConns
	}
	if pc.MinConns > pc.MaxConns {
		return nil, fmt.Errorf("dbpool: MinConns %d is greater than MaxConns %d", pc.MinConns, pc.MaxConns)
	}
	if c.MaxConnLifetime > 0 {
		pc.MaxConnLifetime = c.MaxConnLifetime
	}
	if c.MaxConnIdleTime > 0 {
		pc.MaxConnIdleTime = c.MaxConnIdleTime
	}
	if c.HealthCheckPeriod > 0 {
		pc.HealthCheckPeriod = c.HealthCheckPeriod
	}
	// extended protocol + 不缓存 prepared statement，配合 pgBouncer 的 transaction pooling。
	pc.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec
	if c.AppName != "" {
		pc.ConnConfig.RuntimeParams["application_name"] = c.AppName
	}
	return pc, nil
}

// DB 是 New 建立的一个库的连接池和它的运行参数。打开之后只读，计数器除外。
// 只连一个库时用包级函数（Open / Procedure / Query），它们用的是默认句柄；
// 再连别的库就 New 一个 DB，用它的同名方法。
type DB struct {
	name          string // Config.Name
	pool          *pgxpool.Pool
	beginSQL      string        // BEGIN 加上 SET LOCAL，见 buildBeginSQL
	budget        time.Duration // Config.TransactionTimeout
	commitTimeout time.Duration
	slow          time.Duration // Config.SlowSQL
	stats         procedureCounters
}

// active 是包级函数用的默认句柄。每次 Procedure / Query 都不加锁地读它，只有 Open / Close 写，所以是 atomic：
// 关服时等在途工作超时后照样 Close，晚到的调用拿到 ErrNotOpen，而不是数据竞争。
var active atomic.Pointer[DB]

// New 建立一个库的连接池。和 pgxpool 一样不预先连库：连不上要到第一次用的时候才知道。
func New(ctx context.Context, cfg Config) (*DB, error) {
	pc, err := cfg.poolConfig()
	if err != nil {
		return nil, err
	}
	d := &DB{
		name:          cfg.Name,
		beginSQL:      buildBeginSQL(cfg.StatementTimeout, cfg.IdleInTransactionSessionTimeout, cfg.LockTimeout, cfg.ServerTransactionTimeout),
		budget:        cfg.TransactionTimeout,
		commitTimeout: cfg.CommitTimeout,
		slow:          cfg.SlowSQL,
	}
	if d.commitTimeout <= 0 {
		d.commitTimeout = defaultCommitTimeout
	}
	if cfg.ShowSQL || cfg.SlowSQL > 0 {
		pc.ConnConfig.Tracer = sqlTracer{beginSQL: d.beginSQL, showAll: cfg.ShowSQL, slow: cfg.SlowSQL}
	}
	if d.pool, err = pgxpool.NewWithConfig(ctx, pc); err != nil {
		return nil, err
	}
	return d, nil
}

// Open 用 New 建立默认句柄，之后包级的 Procedure / WithTx / Query 都用它；已经打开时返回 ErrAlreadyOpen。
func Open(ctx context.Context, cfg Config) error {
	if active.Load() != nil {
		return ErrAlreadyOpen
	}
	d, err := New(ctx, cfg)
	if err != nil {
		return err
	}
	if !active.CompareAndSwap(nil, d) {
		d.pool.Close()
		return ErrAlreadyOpen
	}
	return nil
}

// Init 用 pdb.xml 根元素上的参数打开连接池，等价于 Open(ctx, SchemaConfig(pdb))。
func Init(ctx context.Context, pdb *readxml.Schema) error {
	return Open(ctx, SchemaConfig(pdb))
}

// maxServerTimeoutMillis 是 PostgreSQL 里 statement_timeout 等四个超时参数的上限（int32 的毫秒数）。
const maxServerTimeoutMillis = math.MaxInt32

// ceilMillis 把 d 换成毫秒，向上取整：PostgreSQL 里 0 表示不限，不足 1ms 的超时不能变成 0。
// 先除再看余数，不先加：接近上限的 d 加了会溢出。
func ceilMillis(d time.Duration) int64 {
	ms := d.Milliseconds()
	if d%time.Millisecond > 0 {
		ms++
	}
	return ms
}

// buildBeginSQL 拼出每个事务的开头：BEGIN 加上 SET LOCAL。隔离级别写明，不用库、角色的默认值：等到咨询锁之后要读到
// 前一个持有者提交的数据，只有 READ COMMITTED 每条语句重新取快照才行（docs/design.md 第 3 节）。不带参数的 Exec 走简单协议，
// 多条语句一次往返发完——所以无论加不加锁，这几个超时都生效，也不多花往返。
// transaction_timeout 在事务里 SET LOCAL 时从这一刻开始计时（PG 18 实测），和从 BEGIN 算只差这一次往返。
// 超时按毫秒向上取整（ceilMillis）。
func buildBeginSQL(statementTimeout, idleInTransactionSessionTimeout, lockTimeout, transactionTimeout time.Duration) string {
	var b strings.Builder
	b.WriteString("BEGIN ISOLATION LEVEL READ COMMITTED")
	for _, s := range []struct {
		name string
		d    time.Duration
	}{
		{"statement_timeout", statementTimeout},
		{"idle_in_transaction_session_timeout", idleInTransactionSessionTimeout},
		{"lock_timeout", lockTimeout},
		{"transaction_timeout", transactionTimeout},
	} {
		if s.d > 0 {
			fmt.Fprintf(&b, "; SET LOCAL %s = %d", s.name, ceilMillis(s.d))
		}
	}
	return b.String()
}

// Close 关掉默认句柄，重复调用安全。之后包级的 Procedure / Query 返回 ErrNotOpen，可以再 Open。
//
// 必须排在 HTTP 服务优雅关闭**之后**：pgxpool 的 Close 会阻塞到所有借出的连接归还，
// 并拒绝后续的 Acquire——在途请求还没跑完就调它，等于把它们打死在半路。
func Close() {
	if d := active.Swap(nil); d != nil {
		d.Close()
	}
}

// Close 关掉这个句柄的连接池，重复调用安全，时机同包级的 Close。之后再用它，SQL 返回连接池已关闭的错误。
func (d *DB) Close() { d.pool.Close() }

// Query 在事务外执行只读回调：GetByXxx / ListByXxx / GetAll 从连接池读，每次查询各取一条连接，查出来的行只读。
// 不能在事务里调用（返回 ErrInTransaction）：事务里直接查就是，读得到本事务的修改。
//
// 回调里 SQL 出错时，Query 返回这个错误（回调不需要逐个检查）；回调自己的 panic 原样上抛。
// 这里没有事务，SET LOCAL 管不到；回调受 TransactionTimeout 限制（超过返回 ErrTimeout），
// 到期时 pgx 会发取消请求让服务端停下，但不保证送达，
// 兜底要靠角色级的 statement_timeout / transaction_timeout（见 docs/design.md）。
func Query(ctx context.Context, fn func(context.Context) error) error {
	d := active.Load()
	if d == nil {
		return ErrNotOpen
	}
	return d.Query(ctx, fn)
}

// Query 同包级的 Query，用这个句柄的连接池。
func (d *DB) Query(ctx context.Context, fn func(context.Context) error) (err error) {
	if dbctx.InTransaction(ctx) {
		return ErrInTransaction
	}
	if d.budget > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, d.budget, ErrTimeout)
		defer cancel()
	}
	start, pool := time.Now(), &countedPool{pool: d.pool}
	defer func() {
		calls := int(pool.calls.Load())
		d.logSlow(ctx, "slow query callback", time.Since(start), calls, calls)
		if r := recover(); r != nil {
			aerr := dbctx.AbortError(r)
			if aerr == nil {
				panic(r)
			}
			err = aerr
		} else if err == nil {
			err = ctx.Err() // 回调没理会到期、取消：和 Procedure 一样不算成功
		}
		if err = interrupted(ctx, err); overBudget(ctx, err) {
			err = fmt.Errorf("%w: %w", ErrTimeout, err)
		}
	}()
	return fn(dbctx.WithQuerier(ctx, d.name, pool))
}

// interrupted 给取消、到期造成的网络超时补上 ctx 的错误，调用方才认得出来：正在往网络上写时被打断，
// pgx 只返回 "i/o timeout"（正在读时它自己会换成 ctx 的错误）。
func interrupted(ctx context.Context, err error) error {
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() && ctx.Err() != nil && !errors.Is(err, ctx.Err()) {
		return fmt.Errorf("%w: %w", ctx.Err(), err)
	}
	return err
}

// overBudget 报告 err 是不是这次 Procedure / Query 自己的预算到期造成的，
// 而不是调用方的 ctx 到期或被取消（那种情况 context.Cause 不是 ErrTimeout）。
func overBudget(ctx context.Context, err error) bool {
	return err != nil && errors.Is(context.Cause(ctx), ErrTimeout) && !errors.Is(err, ErrTimeout) &&
		(errors.Is(err, context.DeadlineExceeded) || pgconn.Timeout(err))
}

// Stats 是 Open 以来的计数快照，由使用方导出到自己的监控（比如用 expvar.Func 包一层）。
type Stats struct {
	Procedures ProcedureStats

	// ProcedureTime 是每次 Procedure 的耗时：从等池里的连接开始，到 COMMIT / ROLLBACK 有了结果，不含钩子。
	// 不管什么结果都记一次，所以它的 Count 等于 Procedures 各项之和。
	ProcedureTime Histogram

	// LockTime 是加锁的 Procedure 发出 BEGIN 和拿锁的语句、等到结果的耗时（一次往返加上等锁），
	// 拿到、没拿到都记；不加锁的 Procedure 不记。
	LockTime Histogram

	// DBCalls 是所有 Procedure 和数据库逻辑交互的次数：发一次、等一次结果算一次。一条语句是一次，一个 Batch
	// 不管几条也是一次；BEGIN（带着加锁）、COMMIT、ROLLBACK 各算一次。通常等于网络往返次数，但有两样不算在内：
	// 连接空闲超过 1 秒时 pgxpool 借出前的一次 ping，和大结果、大 Batch 分成的多个包。
	//
	// Statements 是其中业务的 SQL 条数，不含事务控制和加锁。两个都除以 ProcedureTime.Count 是每次的平均数：
	// 都很大，说明在循环里逐条查、逐条插；DBCalls 小、Statements 大，说明已经合并成 Batch 了。
	DBCalls    uint64
	Statements uint64

	// HookTime 是提交后（或回滚后）执行全部钩子的耗时，没有注册钩子的 Procedure 不记。调用方实际等的时间是
	// ProcedureTime 加上它。HookPanics 是 panic 的钩子个数（详情在日志里）。
	HookTime   Histogram
	HookPanics uint64

	// Pool 是 pgxpool 的统计：连接数、借连接的次数和等待时间等。没有打开时为 nil。
	Pool *pgxpool.Stat
}

// ProcedureStats 按结果给 Procedure 计数，每次调用只记一项。被拒绝的调用（嵌套、没有打开）不计。
type ProcedureStats struct {
	Committed uint64 // 提交成功
	Busy      uint64 // 咨询锁没拿到（ErrAdvisoryLockNotAcquired）
	TimedOut  uint64 // 超过预算（ErrTimeout）
	Failed    uint64 // 其他原因没有提交：fn 返回错误、SQL 出错、flush 失败、BEGIN 失败、COMMIT 被当成 ROLLBACK、runtime.Goexit
	Panicked  uint64 // fn panic，回滚后原样上抛
	Unknown   uint64 // 提交结果不确定（ErrCommitUnknown）
}

// procedureCounters 由执行 Procedure 的各个 goroutine 不加锁地累加、ReadStats 读取，所以是 atomic。
type procedureCounters struct {
	committed, busy, timedOut, failed, panicked, unknown, hookPanics, dbCalls, statements atomic.Uint64

	procedureTime, lockTime, hookTime histogram
}

// ReadStats 返回默认句柄的计数；没有打开时返回零值。
func ReadStats() Stats {
	d := active.Load()
	if d == nil {
		return Stats{}
	}
	return d.Stats()
}

// Stats 返回这个句柄的计数。
func (d *DB) Stats() Stats {
	return Stats{
		Procedures: ProcedureStats{
			Committed: d.stats.committed.Load(),
			Busy:      d.stats.busy.Load(),
			TimedOut:  d.stats.timedOut.Load(),
			Failed:    d.stats.failed.Load(),
			Panicked:  d.stats.panicked.Load(),
			Unknown:   d.stats.unknown.Load(),
		},
		ProcedureTime: d.stats.procedureTime.snapshot(),
		LockTime:      d.stats.lockTime.snapshot(),
		DBCalls:       d.stats.dbCalls.Load(),
		Statements:    d.stats.statements.Load(),
		HookTime:      d.stats.hookTime.snapshot(),
		HookPanics:    d.stats.hookPanics.Load(),

		Pool: d.pool.Stat(),
	}
}
