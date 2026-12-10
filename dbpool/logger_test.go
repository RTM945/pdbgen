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
	"pdbgen/ptable"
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

// TestBatchLoggedOnce SendBatch 自己就失败时 pgx 调两次 TraceBatchEnd，只记一条。
func TestBatchLoggedOnce(t *testing.T) {
	var buf bytes.Buffer
	useLogger(t, slog.New(slog.NewTextHandler(&buf, nil)))

	b := &pgx.Batch{}
	b.Queue("SELECT 1")
	var tracer sqlTracer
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

	args := []any{int64(1)}
	if n := testing.AllocsPerRun(100, func() { logSQL(t.Context(), time.Now(), "SELECT $1", args, nil) }); n != 0 {
		t.Fatalf("Info 关掉时记一条 SQL 日志不应该分配，实际 %.0f 次", n)
	}
	logSQL(t.Context(), time.Now(), "SELECT $1", args, errors.New("boom"))
	if log := buf.String(); !strings.Contains(log, "level=ERROR") || !strings.Contains(log, "SELECT 1;") {
		t.Fatalf("失败的语句照样要记 Error，实际:\n%s", log)
	}
}
