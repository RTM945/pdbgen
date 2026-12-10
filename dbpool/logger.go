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

// sqlTracer 是 ShowSQL 打开时挂在连接上的 pgx tracer（New），每条语句记一条日志。
// 用 tracer 而不是在 SQLTx 外面包一层：Query 返回时行还没读，执行中的错误（statement_timeout、除零……）
// 要读到那里才出现，耗时也没算完；pgx 等结果读完、Rows 关闭时才调 TraceQueryEnd。
// cost 因此包含调用方逐行 Scan 的时间，不包含等池里连接的时间。
type sqlTracer struct {
	beginSQL string // 事务的 BEGIN（DB.beginSQL），成功时不记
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
	return context.WithValue(ctx, queryTraceKey{}, &queryTrace{start: time.Now(), sql: data.SQL, args: data.Args})
}

func (t sqlTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	q := ctx.Value(queryTraceKey{}).(*queryTrace)
	switch q.sql {
	case t.beginSQL, "commit":
		if data.Err == nil {
			return // 每个事务都有，成功的不记
		}
	case "rollback":
		return // 失败也不记：连接已经断了才会失败，断开的原因前面那条语句记过了（见 DB.rollback）
	}
	logSQL(ctx, q.start, q.sql, q.args, data.Err)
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
	logBatch(ctx, b.start, b.batch, data.Err)
}

// logSQL 记一条语句。先看这个级别会不会输出，不会就不格式化：格式化一条语句要几百纳秒、好几次分配。
func logSQL(ctx context.Context, start time.Time, sql string, args []any, err error) {
	cost := time.Since(start)
	level := slog.LevelInfo
	if err != nil {
		level = slog.LevelError
	}
	l := log()
	if !l.Enabled(ctx, level) {
		return
	}

	// 用 []string 而不是裸 string：项目的 logging handler 会把 []string
	// 按行原样展开，不再给整句加引号、也不转义里面标识符的双引号。
	// 这样日志里的 "user" 这类带引号的表名可以直接复制去 psql 跑。
	attrs := []slog.Attr{slog.Duration("cost", cost), slog.Any("stmt", []string{formatSQL(sql, args)})}
	if err != nil {
		attrs = append(attrs, slog.Any("err", err))
	}
	l.LogAttrs(ctx, level, "sql", attrs...)
}

// logBatch 一次往返里排队的多条语句。它们是一个整体，所以记成一条而不是 N 条，
// 否则日志里看不出"这几条是一起发的"。
func logBatch(ctx context.Context, start time.Time, batch *pgx.Batch, err error) {
	cost := time.Since(start)
	level := slog.LevelInfo
	if err != nil {
		level = slog.LevelError
	}
	l := log()
	if !l.Enabled(ctx, level) {
		return
	}

	stmts := make([]string, 0, len(batch.QueuedQueries))
	for _, q := range batch.QueuedQueries {
		stmts = append(stmts, formatSQL(q.SQL, q.Arguments))
	}
	attrs := []slog.Attr{slog.Duration("cost", cost), slog.Int("count", len(stmts)), slog.Any("stmts", stmts)}
	if err != nil {
		attrs = append(attrs, slog.Any("err", err))
	}
	l.LogAttrs(ctx, level, "sql batch", attrs...)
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
	default:
		return fmt.Sprint(x)
	}
}
