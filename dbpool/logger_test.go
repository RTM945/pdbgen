package dbpool

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"pdbgen/dbctx"
	"pdbgen/internal/example/ptable"
)

func TestFormatSQL(t *testing.T) {
	for _, tc := range []struct {
		sql  string
		args []any
		want string
	}{
		// SQL 里的 % 不是格式动词
		{`SELECT 1 WHERE "name" LIKE 'abc%' AND "id" = $1`, []any{int64(42)}, `SELECT 1 WHERE "name" LIKE 'abc%' AND "id" = 42;`},
		{`SELECT "id" % 10 = $1`, []any{3}, `SELECT "id" % 10 = 3;`},
		{`UPDATE "t" SET "a" = $1, "b" = $2 WHERE "id" = $3`, []any{nil, "it's", int64(7)}, `UPDATE "t" SET "a" = NULL, "b" = 'it''s' WHERE "id" = 7;`},
		{`SELECT $1, $10, $3`, []any{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, `SELECT 1, 10, 3;`},
		{`SELECT $1, $2`, []any{true}, `SELECT true, $2;`},
		// 向量只写开头和维数
		{`SELECT $1, $2`, []any{dbctx.NewVector([]float32{1, 2}), dbctx.NewVector(make([]float32, 1024))}, `SELECT '[1,2]', '[0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0... 1024 dims]';`},
	} {
		if got := formatSQL(tc.sql, tc.args); got != tc.want {
			t.Errorf("formatSQL(%q)\n期望 %s\n实际 %s", tc.sql, tc.want, got)
		}
	}
}

// TestShowSQL ShowSQL 打开时每条语句按执行的结果记一条日志（连库）。
func TestShowSQL(t *testing.T) {
	reopen(t, func(c *Config) { c.ShowSQL = true })
	var buf bytes.Buffer
	useLogger(t, slog.New(slog.NewTextHandler(&buf, nil)))

	// query 在事务里查完所有行，返回这段时间记的日志和事务的错误
	query := func(sql string) (string, error) {
		buf.Reset()
		err := WithTx(t.Context(), func(ctx context.Context) error {
			rows, err := dbctx.SQLTxFromCtx(ctx, ptable.DBName).Query(ctx, sql)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
			}
			return rows.Err()
		})
		return buf.String(), err
	}

	t.Run("成功记 INFO，事务控制语句不记", func(t *testing.T) {
		log, err := query("SELECT 1")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(log, "\n") != 1 || !strings.Contains(log, "level=INFO") || !strings.Contains(log, "SELECT 1;") {
			t.Errorf("应该只有 SELECT 一条，实际:\n%s", log)
		}
	})

	// Query 返回的时候还没读到错误
	t.Run("读行时才出的错记 ERROR", func(t *testing.T) {
		log, err := query("SELECT 1/(n-2) FROM generate_series(1,3) n")
		if err == nil {
			t.Fatal("除零应该报错")
		}
		if strings.Count(log, "\n") != 1 || !strings.Contains(log, "level=ERROR") || !strings.Contains(log, "22012") {
			t.Errorf("应该只有一条 ERROR，带 SQLSTATE 22012（回滚不记），实际:\n%s", log)
		}
	})

	// 每行 9000 字节：服务端边算边发，Query 在第一行到的时候就返回
	t.Run("cost 包含读完所有行", func(t *testing.T) {
		log, err := query("SELECT repeat('x',9000), pg_sleep(0.1) FROM generate_series(1,3)")
		if err != nil {
			t.Fatal(err)
		}
		_, after, _ := strings.Cut(log, "cost=")
		field, _, _ := strings.Cut(after, " ")
		if cost, err := time.ParseDuration(field); err != nil || cost < 290*time.Millisecond {
			t.Errorf("cost 应该有三行的 300ms，实际 %q（%v）:\n%s", field, err, log)
		}
	})

	// 查不到是正常结果，不是 SQL 错误
	t.Run("查不到记 INFO", func(t *testing.T) {
		buf.Reset()
		if err := Query(t.Context(), func(ctx context.Context) error {
			var n int
			err := dbctx.ReaderFromCtx(ctx, ptable.DBName).QueryRow(ctx, "SELECT 1 WHERE false").Scan(&n)
			if !errors.Is(err, pgx.ErrNoRows) {
				t.Errorf("调用方应该拿到 ErrNoRows，实际: %v", err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if log := buf.String(); strings.Count(log, "\n") != 1 || !strings.Contains(log, "level=INFO") {
			t.Errorf("应该只有一条 INFO，实际:\n%s", log)
		}
	})

	// batch 发一个 Batch，返回这段时间记的日志
	batch := func(sqls ...string) string {
		buf.Reset()
		_ = WithTx(t.Context(), func(ctx context.Context) error {
			b := &pgx.Batch{}
			for _, sql := range sqls {
				b.Queue(sql)
			}
			return dbctx.SQLTxFromCtx(ctx, ptable.DBName).SendBatch(ctx, b).Close()
		})
		return buf.String()
	}

	t.Run("batch 合并成一条", func(t *testing.T) {
		log := batch("SELECT 1", "SELECT 2")
		if strings.Count(log, "\n") != 1 || !strings.Contains(log, "level=INFO") || !strings.Contains(log, "count=2") {
			t.Errorf("应该只有一条 INFO，count=2，实际:\n%s", log)
		}
	})
	t.Run("batch 失败记一条 ERROR", func(t *testing.T) {
		log := batch("SELECT 1", "SELECT 1/0")
		if strings.Count(log, "\n") != 1 || !strings.Contains(log, "level=ERROR") || !strings.Contains(log, "22012") {
			t.Errorf("应该只有一条 ERROR，带 SQLSTATE 22012，实际:\n%s", log)
		}
	})
}

// TestSlowSQL 只配 SlowSQL：慢的记 WARN，失败的记 ERROR，其余（包括 BEGIN / COMMIT）不记（连库）。
func TestSlowSQL(t *testing.T) {
	reopen(t, func(c *Config) { c.ShowSQL, c.SlowSQL = false, 300*time.Millisecond })
	var buf bytes.Buffer
	useLogger(t, slog.New(slog.NewTextHandler(&buf, nil)))

	for _, tc := range []struct {
		name  string
		batch bool
		sql   string
		want  string // 空表示不记
	}{
		{"快的不记", false, "SELECT 1", ""},
		{"慢的记 WARN", false, "SELECT pg_sleep(0.35)", "level=WARN msg=sql "},
		{"失败的记 ERROR", false, "SELECT 1/0", "level=ERROR msg=sql "},
		{"快的 batch 不记", true, "SELECT 1", ""},
		{"慢的 batch 记 WARN", true, "SELECT pg_sleep(0.35)", `level=WARN msg="sql batch" `},
		{"失败的 batch 记 ERROR", true, "SELECT 1/0", `level=ERROR msg="sql batch" `},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf.Reset()
			_ = WithTx(t.Context(), func(ctx context.Context) error {
				tx := dbctx.SQLTxFromCtx(ctx, ptable.DBName)
				if tc.batch {
					b := &pgx.Batch{}
					b.Queue(tc.sql)
					return tx.SendBatch(ctx, b).Close()
				}
				_, err := tx.Exec(ctx, tc.sql)
				return err
			})
			var log string
			for line := range strings.Lines(buf.String()) { // 事务本身也慢，另有一条（TestSlowProcedureLog）
				if !strings.Contains(line, `msg="slow procedure"`) {
					log += line
				}
			}
			if tc.want == "" {
				if log != "" {
					t.Errorf("不应该有日志，实际:\n%s", log)
				}
			} else if strings.Count(log, "\n") != 1 || !strings.Contains(log, tc.want) || !strings.Contains(log, tc.sql+";") {
				t.Errorf("应该只有一条 %q，实际:\n%s", tc.want, log)
			}
		})
	}
}

// TestSQLLogLevel 哪些语句记、记什么级别。BEGIN / COMMIT 平时不记，慢了、失败了才记。
func TestSQLLogLevel(t *testing.T) {
	boom, none := errors.New("boom"), slog.Level(-100)
	for _, tc := range []struct {
		tracer  sqlTracer
		cost    time.Duration
		control bool
		err     error
		want    slog.Level
	}{
		{sqlTracer{showAll: true}, time.Hour, false, nil, slog.LevelInfo}, // 没配 SlowSQL，不分快慢
		{sqlTracer{showAll: true}, time.Hour, true, nil, none},
		{sqlTracer{showAll: true, slow: time.Second}, time.Second, false, nil, slog.LevelWarn},
		{sqlTracer{showAll: true, slow: time.Second}, time.Second - 1, false, nil, slog.LevelInfo},
		{sqlTracer{slow: time.Second}, time.Second - 1, false, nil, none},
		{sqlTracer{slow: time.Second}, time.Second, true, nil, slog.LevelWarn},
		{sqlTracer{slow: time.Second}, 0, true, boom, slog.LevelError},
		{sqlTracer{slow: time.Second}, time.Hour, false, boom, slog.LevelError},
	} {
		got, ok := tc.tracer.level(tc.cost, tc.control, tc.err)
		if !ok {
			got = none
		}
		if got != tc.want {
			t.Errorf("%+v cost=%v control=%v err=%v: 期望 %v，实际 %v", tc.tracer, tc.cost, tc.control, tc.err, tc.want, got)
		}
	}
}

// TestBatchLoggedOnce SendBatch 自己就失败时 pgx 调两次 TraceBatchEnd，只记一条。
func TestBatchLoggedOnce(t *testing.T) {
	var buf bytes.Buffer
	useLogger(t, slog.New(slog.NewTextHandler(&buf, nil)))

	b := &pgx.Batch{}
	b.Queue("SELECT 1")
	var tracer sqlTracer // 零值：失败的照样记
	ctx := tracer.TraceBatchStart(t.Context(), nil, pgx.TraceBatchStartData{Batch: b})
	for range 2 {
		tracer.TraceBatchEnd(ctx, nil, pgx.TraceBatchEndData{Err: errors.New("boom")})
	}
	if log := buf.String(); strings.Count(log, "\n") != 1 || !strings.Contains(log, "level=ERROR") {
		t.Fatalf("应该只有一条 ERROR，实际:\n%s", log)
	}
}

// useLogger 在这个测试里把 pdbgen 的日志换成 l，结束时换回去。
func useLogger(t *testing.T, l *slog.Logger) {
	old := sqlLog.Load()
	SetLogger(l)
	t.Cleanup(func() { SetLogger(old) })
}

// TestLogSkipsDisabledLevel 级别关掉时不格式化语句：showSQL 打开、Info 却不输出时，不该白付格式化的开销。
func TestLogSkipsDisabledLevel(t *testing.T) {
	var buf bytes.Buffer
	useLogger(t, slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelError})))

	tracer, args := sqlTracer{showAll: true}, []any{int64(1)}
	if n := testing.AllocsPerRun(100, func() { tracer.logSQL(t.Context(), 0, "SELECT $1", args, nil) }); n != 0 {
		t.Fatalf("Info 关掉时记一条 SQL 日志不应该分配，实际 %.0f 次", n)
	}
	tracer.logSQL(t.Context(), 0, "SELECT $1", args, errors.New("boom"))
	if log := buf.String(); !strings.Contains(log, "level=ERROR") || !strings.Contains(log, "SELECT 1;") {
		t.Fatalf("失败的语句照样要记 Error，实际:\n%s", log)
	}
}

// TestLogHidesArguments 只开 SlowSQL（线上的写法）时，慢的、失败的语句只记模板；参数里的玩家数据不进日志。
// 打开 ShowSQL 才带参数。两种都限制长度。
func TestLogHidesArguments(t *testing.T) {
	var buf bytes.Buffer
	useLogger(t, slog.New(slog.NewTextHandler(&buf, nil)))
	const sql, secret = `UPDATE t SET token = $1`, "secret-token"
	batch := func(n int, arg string) *pgx.Batch {
		b := &pgx.Batch{}
		for range n {
			b.Queue(sql, arg)
		}
		return b
	}
	for _, showAll := range []bool{false, true} {
		tracer := sqlTracer{showAll: showAll, slow: time.Millisecond}
		for name, write := range map[string]func(){
			"慢的":       func() { tracer.logSQL(t.Context(), time.Second, sql, []any{secret}, nil) },
			"失败的":      func() { tracer.logSQL(t.Context(), 0, sql, []any{secret}, errors.New("boom")) },
			"慢的 batch": func() { tracer.logBatch(t.Context(), time.Second, batch(2, secret), nil) },
		} {
			buf.Reset()
			write()
			if log := buf.String(); strings.Contains(log, secret) != showAll || strings.Contains(log, "token = $1;") == showAll {
				t.Errorf("showAll=%v %s: 日志不对:\n%s", showAll, name, log)
			}
		}
	}

	tracer := sqlTracer{showAll: true}
	buf.Reset()
	tracer.logSQL(t.Context(), 0, sql, []any{strings.Repeat("长", 1<<20)}, nil)
	if n := buf.Len(); n > maxLogSQL+200 || !strings.Contains(buf.String(), "bytes") {
		t.Errorf("长语句应该截短，实际 %d 字节", n)
	}
	buf.Reset()
	tracer.logBatch(t.Context(), 0, batch(1000, "x"), nil)
	if log := buf.String(); strings.Count(log, "UPDATE") != maxLogStatements || !strings.Contains(log, "count=1000") || !strings.Contains(log, "950 more statements") {
		t.Errorf("batch 应该只记前 %d 条，实际 %d 条", maxLogStatements, strings.Count(log, "UPDATE"))
	}
}
