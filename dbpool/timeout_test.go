package dbpool

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"pdbgen/dbctx"
	"pdbgen/internal/example/ptable"
	"pdbgen/readxml"
)

func TestBuildBeginSQL(t *testing.T) {
	const begin = "BEGIN ISOLATION LEVEL READ COMMITTED"
	if got := buildBeginSQL(0, 0, 0, 0); got != begin {
		t.Fatalf("没配超时时只有 BEGIN，实际 %q", got)
	}
	want := begin + "; SET LOCAL statement_timeout = 5000; SET LOCAL lock_timeout = 1000"
	if got := buildBeginSQL(5*time.Second, 0, time.Second, 0); got != want {
		t.Fatalf("期望 %q，实际 %q", want, got)
	}
	// 不足 1ms 的超时向上取整：PostgreSQL 里 0 表示不限
	want = begin + "; SET LOCAL idle_in_transaction_session_timeout = 1"
	if got := buildBeginSQL(0, 300*time.Microsecond, 0, 0); got != want {
		t.Fatalf("期望 %q，实际 %q", want, got)
	}
	want = begin + "; SET LOCAL transaction_timeout = 8000"
	if got := buildBeginSQL(0, 0, 0, 8*time.Second); got != want {
		t.Fatalf("期望 %q，实际 %q", want, got)
	}
}

func TestCeilMillis(t *testing.T) {
	for d, want := range map[time.Duration]int64{
		0: 0, 1: 1, 300 * time.Microsecond: 1, time.Millisecond: 1, time.Millisecond + 1: 2, 1500 * time.Microsecond: 2,
		5 * time.Second: 5000, math.MaxInt64: math.MaxInt64/1_000_000 + 1, // 不溢出
	} {
		if got := ceilMillis(d); got != want {
			t.Errorf("ceilMillis(%v) = %d，期望 %d", d, got, want)
		}
	}
}

// openXML 用 <pdb> 上的这些属性开一个句柄。连接池不预先连库，这里不需要数据库。
func openXML(t *testing.T, attrs string) (*DB, error) {
	t.Helper()
	s, err := readxml.ParseSchema(strings.NewReader("<pdb "+attrs+"/>"), "pdb.xml")
	if err != nil {
		t.Fatal(err)
	}
	d, err := New(t.Context(), SchemaConfig(s))
	if err == nil {
		t.Cleanup(d.Close)
	}
	return d, err
}

// TestDurationsFromXML 每个时长属性单独写时，只有对应的 Config 字段有值，精度不丢；0 和没写一样。
func TestDurationsFromXML(t *testing.T) {
	for attr, field := range map[string]func(*Config) *time.Duration{
		"poolMaxConnLifetime":             func(c *Config) *time.Duration { return &c.MaxConnLifetime },
		"poolMaxConnIdleTime":             func(c *Config) *time.Duration { return &c.MaxConnIdleTime },
		"poolHealthCheckPeriod":           func(c *Config) *time.Duration { return &c.HealthCheckPeriod },
		"statementTimeout":                func(c *Config) *time.Duration { return &c.StatementTimeout },
		"idleInTransactionSessionTimeout": func(c *Config) *time.Duration { return &c.IdleInTransactionSessionTimeout },
		"lockTimeout":                     func(c *Config) *time.Duration { return &c.LockTimeout },
		"transactionTimeout":              func(c *Config) *time.Duration { return &c.TransactionTimeout },
		"serverTransactionTimeout":        func(c *Config) *time.Duration { return &c.ServerTransactionTimeout },
		"commitTimeout":                   func(c *Config) *time.Duration { return &c.CommitTimeout },
		"slowSQL":                         func(c *Config) *time.Duration { return &c.SlowSQL },
	} {
		for value, d := range map[string]time.Duration{
			"300µs": 300 * time.Microsecond, "1.5s": 1500 * time.Millisecond, "1m30s": 90 * time.Second, "1h": time.Hour, "0": 0, "0s": 0,
		} {
			s, err := readxml.ParseSchema(strings.NewReader(fmt.Sprintf(`<pdb %s=%q/>`, attr, value)), "pdb.xml")
			if err != nil {
				t.Fatal(err)
			}
			var want Config
			*field(&want) = d
			if got := SchemaConfig(s); got != want {
				t.Errorf("%s=%q: 期望 %+v，实际 %+v", attr, value, want, got)
			}
		}
	}
}

// TestDurationPrecision 连接池、客户端预算、COMMIT 的上限、慢 SQL 用原始精度，只有拼进 BEGIN 的四项取整到毫秒。
func TestDurationPrecision(t *testing.T) {
	d, err := openXML(t, `url="postgres://x@127.0.0.1:1/x"
		poolMaxConnLifetime="1h0.5ms" poolMaxConnIdleTime="30m1ns" poolHealthCheckPeriod="1m0.3s"
		statementTimeout="300µs" idleInTransactionSessionTimeout="1.5ms" lockTimeout="1.000001s"
		transactionTimeout="1.25ms" serverTransactionTimeout="1.5ms" commitTimeout="2.5ms" slowSQL="150µs"`)
	if err != nil {
		t.Fatal(err)
	}
	if d.budget != 1250*time.Microsecond || d.commitTimeout != 2500*time.Microsecond || d.slow != 150*time.Microsecond {
		t.Errorf("预算 %v、COMMIT 上限 %v、慢 SQL %v 丢了精度", d.budget, d.commitTimeout, d.slow)
	}
	pc := d.pool.Config()
	if pc.MaxConnLifetime != time.Hour+500*time.Microsecond || pc.MaxConnIdleTime != 30*time.Minute+1 || pc.HealthCheckPeriod != 60300*time.Millisecond {
		t.Errorf("连接池的时长丢了精度: %v %v %v", pc.MaxConnLifetime, pc.MaxConnIdleTime, pc.HealthCheckPeriod)
	}
	if tr, ok := pc.ConnConfig.Tracer.(sqlTracer); !ok || tr.showAll || tr.slow != 150*time.Microsecond {
		t.Errorf("慢 SQL 的 tracer 不对: %+v", pc.ConnConfig.Tracer)
	}
	want := "BEGIN ISOLATION LEVEL READ COMMITTED; SET LOCAL statement_timeout = 1; SET LOCAL idle_in_transaction_session_timeout = 2" +
		"; SET LOCAL lock_timeout = 1001; SET LOCAL transaction_timeout = 2"
	if d.beginSQL != want {
		t.Errorf("期望 %q，实际 %q", want, d.beginSQL)
	}
}

// TestZeroDurationsUseDefaults 时长没写、写成 0 都用默认值：连接池用连接串里的，不下发服务端超时，COMMIT 最多等 30s，不记慢 SQL。
func TestZeroDurationsUseDefaults(t *testing.T) {
	const url = `url="postgres://x@127.0.0.1:1/x?pool_max_conn_lifetime=7m&amp;pool_max_conn_idle_time=3m&amp;pool_health_check_period=40s" `
	for name, attrs := range map[string]string{
		"没写": "",
		"写成 0": `poolMaxConnLifetime="0" poolMaxConnIdleTime="0s" poolHealthCheckPeriod="0" statementTimeout="0" idleInTransactionSessionTimeout="0s"
			lockTimeout="0" transactionTimeout="0" serverTransactionTimeout="0" commitTimeout="0" slowSQL="0"`,
	} {
		t.Run(name, func(t *testing.T) {
			d, err := openXML(t, url+attrs)
			if err != nil {
				t.Fatal(err)
			}
			pc := d.pool.Config()
			if pc.MaxConnLifetime != 7*time.Minute || pc.MaxConnIdleTime != 3*time.Minute || pc.HealthCheckPeriod != 40*time.Second {
				t.Errorf("连接池应该用连接串里的值: %v %v %v", pc.MaxConnLifetime, pc.MaxConnIdleTime, pc.HealthCheckPeriod)
			}
			if d.beginSQL != "BEGIN ISOLATION LEVEL READ COMMITTED" || d.budget != 0 || d.commitTimeout != 30*time.Second || d.slow != 0 || pc.ConnConfig.Tracer != nil {
				t.Errorf("默认值不对: %+v tracer=%v", d, pc.ConnConfig.Tracer)
			}

			// showSQL 不看 slowSQL
			if d, err = openXML(t, url+attrs+` showSQL="true"`); err != nil {
				t.Fatal(err)
			}
			if tr, ok := d.pool.Config().ConnConfig.Tracer.(sqlTracer); !ok || !tr.showAll || tr.slow != 0 {
				t.Errorf("showSQL 应该照样生效: %+v", d.pool.Config().ConnConfig.Tracer)
			}
		})
	}
}

// TestServerTimeoutLimit 拼进 BEGIN 的四项取整后不能超过 PostgreSQL 的上限 2147483647ms，超过 1ns 也报错，写明是哪一项；
// 其余的时长没有这个限制。pdb.xml 和直接写的 Config 一样检查。
func TestServerTimeoutLimit(t *testing.T) {
	const limit = math.MaxInt32 * time.Millisecond
	for name, set := range map[string]func(*Config, time.Duration){
		"StatementTimeout":                func(c *Config, d time.Duration) { c.StatementTimeout = d },
		"IdleInTransactionSessionTimeout": func(c *Config, d time.Duration) { c.IdleInTransactionSessionTimeout = d },
		"LockTimeout":                     func(c *Config, d time.Duration) { c.LockTimeout = d },
		"ServerTransactionTimeout":        func(c *Config, d time.Duration) { c.ServerTransactionTimeout = d },
	} {
		cfg := Config{URL: "postgres://x@127.0.0.1:1/x"}
		for _, d := range []time.Duration{limit, limit - 1} {
			set(&cfg, d)
			if _, err := cfg.poolConfig(); err != nil {
				t.Errorf("%s=%v 应该可以: %v", name, d, err)
			}
		}
		for _, d := range []time.Duration{limit + 1, math.MaxInt64} {
			set(&cfg, d)
			if _, err := New(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "dbpool: "+name+" ") || !strings.Contains(err.Error(), "2147483647ms") {
				t.Errorf("%s=%v 应该报错并写明是哪一项，实际: %v", name, d, err)
			}
		}

		attr := strings.ToLower(name[:1]) + name[1:]
		if _, err := openXML(t, `url="postgres://x@127.0.0.1:1/x" `+attr+`="2147483647ms"`); err != nil {
			t.Errorf("%s 等于上限应该可以: %v", attr, err)
		}
		if _, err := openXML(t, `url="postgres://x@127.0.0.1:1/x" `+attr+`="2147483647ms1ns"`); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s 超过上限 1ns 应该报错，实际: %v", attr, err)
		}
	}

	const big = 1000 * 24 * time.Hour
	if _, err := (Config{URL: "postgres://x@127.0.0.1:1/x", MaxConnLifetime: big, MaxConnIdleTime: big, HealthCheckPeriod: big,
		TransactionTimeout: big, CommitTimeout: big, SlowSQL: big}).poolConfig(); err != nil {
		t.Errorf("其余的时长没有上限: %v", err)
	}
}

// TestServerTimeoutsReachPostgres 小数毫秒取整后下发，上限值 PostgreSQL 也认（连库）。
func TestServerTimeoutsReachPostgres(t *testing.T) {
	reopen(t, func(c *Config) {
		c.StatementTimeout = math.MaxInt32 * time.Millisecond
		c.IdleInTransactionSessionTimeout = 5*time.Second + 1
		c.LockTimeout = 1500*time.Millisecond + 300*time.Microsecond
	})
	var got string
	if err := WithTx(t.Context(), func(ctx context.Context) error {
		return dbctx.SQLTxFromCtx(ctx, ptable.DBName).QueryRow(ctx, `SELECT string_agg(setting, ',' ORDER BY name) FROM pg_settings
			WHERE name IN ('statement_timeout', 'idle_in_transaction_session_timeout', 'lock_timeout')`).Scan(&got)
	}); err != nil {
		t.Fatal(err)
	}
	if want := "5001,1501,2147483647"; got != want {
		t.Fatalf("期望 %s，实际 %s", want, got)
	}
}

// TestServerTransactionTimeoutMustExceedBudget 服务端的 transaction_timeout 不比客户端预算长时 Open 报错：
// 否则服务端先断开会话，调用方拿到的是断连而不是 ErrTimeout。
func TestServerTransactionTimeoutMustExceedBudget(t *testing.T) {
	for _, tc := range []struct {
		budget, server time.Duration
		ok             bool
	}{
		{0, 0, true}, {5 * time.Second, 0, true}, {0, 5 * time.Second, true},
		{5 * time.Second, 8 * time.Second, true},
		{5 * time.Second, 5 * time.Second, false}, {5 * time.Second, time.Second, false},
		// 比较原始的时长，不是取整后的毫秒
		{1100 * time.Microsecond, 1200 * time.Microsecond, true}, {1200 * time.Microsecond, 1100 * time.Microsecond, false},
		{5 * time.Second, 5*time.Second + 1, true},
	} {
		_, err := Config{URL: "postgres://x@127.0.0.1/x", TransactionTimeout: tc.budget, ServerTransactionTimeout: tc.server}.poolConfig()
		if (err == nil) != tc.ok {
			t.Errorf("TransactionTimeout=%v ServerTransactionTimeout=%v：期望 ok=%v，实际 err=%v", tc.budget, tc.server, tc.ok, err)
		}
	}
}

// TestServerTransactionTimeoutEndsSlowTransaction 每条语句都不慢、加起来超过 transaction_timeout 的事务，
// 服务端会断开会话。要 PG 17+，更早的库跳过。
func TestServerTransactionTimeoutEndsSlowTransaction(t *testing.T) {
	setupTestDB(t)
	var version int
	if err := Query(t.Context(), func(ctx context.Context) error {
		return dbctx.ReaderFromCtx(ctx, ptable.DBName).QueryRow(ctx, "SELECT current_setting('server_version_num')::int").Scan(&version)
	}); err != nil {
		t.Fatalf("查版本失败: %v", err)
	}
	if version < 170000 {
		t.Skipf("transaction_timeout 要 PG 17+，测试库是 %d", version)
	}
	reopen(t, func(c *Config) {
		c.StatementTimeout = time.Second
		c.TransactionTimeout = 0 // 只看服务端
		c.ServerTransactionTimeout = 300 * time.Millisecond
	})

	start := time.Now()
	err := WithTx(t.Context(), func(ctx context.Context) error {
		for range 10 {
			if _, err := dbctx.SQLTxFromCtx(ctx, ptable.DBName).Exec(ctx, "SELECT pg_sleep(0.1)"); err != nil {
				return err
			}
		}
		return nil
	})
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != "25P04" {
		t.Fatalf("期望 transaction_timeout 断开会话（25P04），实际: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 800*time.Millisecond {
		t.Fatalf("应该在 300ms 左右结束，实际 %v", elapsed)
	}
}

// TestTimeoutsApplyToEveryTransaction pdb.xml 里的三个超时对所有事务生效，不管加不加锁。
func TestTimeoutsApplyToEveryTransaction(t *testing.T) {
	setupTestDB(t)

	key := time.Now().UnixNano()
	for name, lock := range map[string]LockSpec{
		"不加锁":       {},
		"try 锁":     TryAdvisoryLock(key),
		"双 int32 锁": AdvisoryLock2(1, int32(key)),
	} {
		t.Run(name, func(t *testing.T) {
			var got [3]int
			err := Procedure(t.Context(), ProcedureOptions{Lock: lock}, func(ctx context.Context) error {
				return dbctx.SQLTxFromCtx(ctx, ptable.DBName).QueryRow(ctx, `SELECT
					(SELECT setting::int FROM pg_settings WHERE name = 'statement_timeout'),
					(SELECT setting::int FROM pg_settings WHERE name = 'idle_in_transaction_session_timeout'),
					(SELECT setting::int FROM pg_settings WHERE name = 'lock_timeout')`,
				).Scan(&got[0], &got[1], &got[2])
			})
			if err != nil {
				t.Fatalf("事务失败: %v", err)
			}
			want := [3]int{int(testSchema.StatementTimeout.Milliseconds()), int(testSchema.IdleInTransactionSessionTimeout.Milliseconds()), int(testSchema.LockTimeout.Milliseconds())}
			for i := range want {
				if want[i] > 0 && got[i] != want[i] {
					t.Fatalf("事务里的超时应该是 pdb.xml 的配置 %v，实际 %v", want, got)
				}
			}
		})
	}
}

// TestStatementTimeoutAppliesWithoutLock 不加锁的事务里，慢语句同样会被服务端的 statement_timeout 取消。
func TestStatementTimeoutAppliesWithoutLock(t *testing.T) {
	reopen(t, func(c *Config) { c.StatementTimeout = 50 * time.Millisecond })

	err := WithTx(t.Context(), func(ctx context.Context) error {
		_, err := dbctx.SQLTxFromCtx(ctx, ptable.DBName).Exec(ctx, "SELECT pg_sleep(1)")
		return err
	})
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != "57014" {
		t.Fatalf("期望 statement_timeout 取消语句（57014），实际: %v", err)
	}
}

// TestQueryHasBudget dbpool.Query 的回调也受 transactionTimeout 的预算限制。
func TestQueryHasBudget(t *testing.T) {
	reopen(t, func(c *Config) { c.TransactionTimeout = time.Second })

	var deadline time.Time
	var ok bool
	if err := Query(t.Context(), func(ctx context.Context) error {
		deadline, ok = ctx.Deadline()
		return nil
	}); err != nil {
		t.Fatalf("Query 失败: %v", err)
	}
	if !ok || time.Until(deadline) > time.Second {
		t.Fatalf("Query 的 ctx 应该带 1s 以内的 deadline，实际 ok=%v deadline=%v", ok, deadline)
	}
}

func TestEarliest(t *testing.T) {
	for _, tc := range []struct{ a, b, want time.Duration }{
		{0, 0, 0}, {time.Second, 0, time.Second}, {0, time.Second, time.Second},
		{time.Second, 2 * time.Second, time.Second}, {3 * time.Second, 2 * time.Second, 2 * time.Second},
		{-1, time.Second, time.Second},
	} {
		if got := earliest(tc.a, tc.b); got != tc.want {
			t.Errorf("earliest(%v, %v) = %v，期望 %v", tc.a, tc.b, got, tc.want)
		}
	}
}

// TestTimeoutCancelsServerStatement 客户端预算到期后 pgx 在后台发 CancelRequest，服务端的语句跟着停：
// Query 没有 SET LOCAL，这里也没有别的服务端超时。
func TestTimeoutCancelsServerStatement(t *testing.T) {
	setupTestDB(t)
	reopen(t, func(c *Config) { c.TransactionTimeout = 300 * time.Millisecond })

	err := Query(t.Context(), func(ctx context.Context) error {
		var n int
		return dbctx.ReaderFromCtx(ctx, ptable.DBName).QueryRow(ctx, "SELECT 1 FROM pg_sleep(20) /* cancel probe */").Scan(&n)
	})
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("期望 ErrTimeout，实际 %v", err)
	}
	// 直接用连接池查：上面的预算太短，不适合用来轮询
	const running = `SELECT count(*) FROM pg_stat_activity WHERE state = 'active' AND query LIKE '%/* cancel probe */' AND pid <> pg_backend_pid()`
	deadline := time.Now().Add(5 * time.Second)
	for {
		var n int
		if err := active.Load().pool.QueryRow(t.Context(), running).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("超时 5 秒后服务端还在跑这条语句")
		}
		time.Sleep(50 * time.Millisecond)
	}
}
