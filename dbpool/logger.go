package dbpool

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"pdbgen/dbctx"
)

// SetLogger 换掉 pdbgen 日志（SQL 日志、钩子 panic）的落点，不设就用 slog.Default()。
// 任何时候都可以调用，包括 Open 之后、请求进行当中。
//
// nil 表示回落到 slog.Default()，而且是**调用时**才解析——所以应用之后再 slog.SetDefault 也来得及。
func SetLogger(l *slog.Logger) { sqlLog.Store(l) }

// sqlLog 见 SetLogger。SetLogger 随时可能写，每条日志都不加锁地读，所以是 atomic。
var sqlLog atomic.Pointer[slog.Logger]

func log() *slog.Logger {
	if l := sqlLog.Load(); l != nil {
		return l
	}
	return slog.Default()
}

// sqlTracer 是 ShowSQL 打开或者配了 SlowSQL 时挂在连接上的 pgx tracer（New），记哪些语句见 level。
// 用 tracer 而不是在 SQLTx 外面包一层：Query 返回时行还没读，执行中的错误（statement_timeout、除零……）
// 要读到那里才出现，耗时也没算完；pgx 等结果读完、Rows 关闭时才调 TraceQueryEnd。
// cost 因此包含调用方逐行 Scan 的时间，不包含等池里连接的时间。
type sqlTracer struct {
	beginSQL string        // 事务的 BEGIN（DB.beginSQL），不慢、没失败时不记
	showAll  bool          // Config.ShowSQL：每条语句都记，带参数的字面量；没打开时只记 SQL 模板
	slow     time.Duration // Config.SlowSQL：达到它的记 Warn，0 表示不分快慢
}

// level 决定一条语句（或一个 Batch）记不记、记什么级别。control 是每个事务都有的 BEGIN / COMMIT。
func (t sqlTracer) level(cost time.Duration, control bool, err error) (level slog.Level, ok bool) {
	switch {
	case err != nil:
		return slog.LevelError, true
	case t.slow > 0 && cost >= t.slow:
		return slog.LevelWarn, true
	}
	return slog.LevelInfo, t.showAll && !control
}

// pgx 在运行时断言 Tracer 有没有实现 BatchTracer，签名写错了编译不报错、batch 不记日志。
var _ pgx.BatchTracer = sqlTracer{}

type (
	queryTraceKey struct{}
	batchTraceKey struct{}
)

type queryTrace struct {
	start time.Time
	sql   string
	args  []any
}

type batchTrace struct {
	start  time.Time
	batch  *pgx.Batch
	logged bool
}

func (t sqlTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	args := data.Args
	if len(args) > 0 {
		if _, ok := args[0].(pgx.QueryExecMode); ok { // pgx 的选项，不是 $1
			args = args[1:]
		}
	}
	return context.WithValue(ctx, queryTraceKey{}, &queryTrace{start: time.Now(), sql: data.SQL, args: args})
}

func (t sqlTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	q := ctx.Value(queryTraceKey{}).(*queryTrace)
	if q.sql == "rollback" {
		return // 失败也不记：连接已经断了才会失败，断开的原因前面那条语句记过了（见 DB.rollback）
	}
	t.logSQL(ctx, time.Since(q.start), q.sql, q.args, data.Err)
}

func (t sqlTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchStartData) context.Context {
	return context.WithValue(ctx, batchTraceKey{}, &batchTrace{start: time.Now(), batch: data.Batch})
}

func (t sqlTracer) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}

func (t sqlTracer) TraceBatchEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchEndData) {
	b := ctx.Value(batchTraceKey{}).(*batchTrace)
	if b.logged {
		return // SendBatch 自己就失败时，pgx 在 SendBatch 和 Close 里各调一次
	}
	b.logged = true
	t.logBatch(ctx, time.Since(b.start), b.batch, data.Err)
}

// logSQL 记一条语句。先看这个级别会不会输出，不会就不格式化：格式化一条语句要几百纳秒、好几次分配。
func (t sqlTracer) logSQL(ctx context.Context, cost time.Duration, sql string, args []any, err error) {
	level, ok := t.level(cost, sql == t.beginSQL || sql == "commit", err)
	l := log()
	if !ok || !l.Enabled(ctx, level) {
		return
	}

	// 用 []string 而不是裸 string：项目的 logging handler 会把 []string
	// 按行原样展开，不再给整句加引号、也不转义里面标识符的双引号。
	// 这样日志里的 "user" 这类带引号的表名可以直接复制去 psql 跑。
	attrs := []slog.Attr{slog.Duration("cost", cost), slog.Any("stmt", []string{t.statement(sql, args)})}
	if err != nil {
		attrs = append(attrs, slog.Any("err", err))
	}
	l.LogAttrs(ctx, level, "sql", attrs...)
}

// logBatch 一次往返里排队的多条语句。它们是一个整体，所以记成一条而不是 N 条，
// 否则日志里看不出"这几条是一起发的"。
func (t sqlTracer) logBatch(ctx context.Context, cost time.Duration, batch *pgx.Batch, err error) {
	level, ok := t.level(cost, false, err)
	l := log()
	if !ok || !l.Enabled(ctx, level) {
		return
	}

	count := len(batch.QueuedQueries)
	stmts := make([]string, 0, min(count, maxLogStatements+1))
	for _, q := range batch.QueuedQueries[:min(count, maxLogStatements)] {
		stmts = append(stmts, t.statement(q.SQL, q.Arguments))
	}
	if count > maxLogStatements {
		stmts = append(stmts, fmt.Sprintf("-- %d more statements", count-maxLogStatements))
	}
	attrs := []slog.Attr{slog.Duration("cost", cost), slog.Int("count", count), slog.Any("stmts", stmts)}
	if err != nil {
		attrs = append(attrs, slog.Any("err", err))
	}
	l.LogAttrs(ctx, level, "sql batch", attrs...)
}

// logSlow 记一次耗时达到 SlowSQL 的 Procedure / Query 和它与数据库交互的次数。每条语句都不慢、
// 只是次数太多（循环里逐条查）的，看语句日志发现不了，要靠它。ctx 带着调用方的值，日志 handler 能取出是哪个请求。
func (d *DB) logSlow(ctx context.Context, msg string, cost time.Duration, calls, statements int) {
	if d.slow > 0 && cost >= d.slow {
		log().LogAttrs(ctx, slog.LevelWarn, msg,
			slog.Duration("cost", cost), slog.Int("calls", calls), slog.Int("statements", statements))
	}
}

// 一条日志的上限：一条语句的字节数，一个 Batch 的语句数。
const (
	maxLogSQL        = 8 << 10
	maxLogStatements = 50
)

// statement 是写进日志的语句。参数里有玩家的数据（token、聊天内容、资产），只有明确打开 ShowSQL 才写进日志。
func (t sqlTracer) statement(sql string, args []any) string {
	if !t.showAll {
		args = nil // 占位符原样保留
	}
	s := formatSQL(sql, args)
	if len(s) > maxLogSQL {
		s = strings.ToValidUTF8(s[:maxLogSQL], "") + fmt.Sprintf("... %d bytes", len(s))
	}
	return s
}

var placeholderRE = regexp.MustCompile(`\$[1-9][0-9]*`)

// formatSQL 把 $1 这类占位符换成参数的字面量，日志里的语句可以直接粘去 psql 跑。
// 直接替换文本，不经过 fmt 的格式串，SQL 里的 % 原样保留。
func formatSQL(sql string, args []any) string {
	sql = placeholderRE.ReplaceAllStringFunc(sql, func(p string) string {
		if n, _ := strconv.Atoi(p[1:]); n <= len(args) {
			return sqlLiteral(args[n-1])
		}
		return p
	})
	sql = strings.TrimSpace(sql)
	if !strings.HasSuffix(sql, ";") {
		sql += ";"
	}
	return sql
}

// sqlLiteral 把参数写成 SQL 字面量。
func sqlLiteral(v any) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case string:
		return "'" + strings.ReplaceAll(x, "'", "''") + "'"
	case dbctx.Vector:
		// 一条向量上千个数，只写开头和维数，这样的语句不能直接粘去 psql 跑
		head := string(x[:min(len(x), 32)])
		if len(head) < len(x) {
			head += fmt.Sprintf("... %d dims]", strings.Count(string(x), ",")+1)
		}
		return "'" + head + "'"
	default:
		return fmt.Sprint(x)
	}
}
