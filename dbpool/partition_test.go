package dbpool

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"pdbgen/dbctx"
	"pdbgen/dbpool/testdata/partition/ptable"
)

// partitionTestSchema 是 testdata/partition/pdb.xml 的 schema，只有这里的测试用：开始时重建，结束时删掉。
const partitionTestSchema = `"pdbgen_partition_test"`

// setupPartitionTable 建分区表的父表（不带分区）。
func setupPartitionTable(t *testing.T) {
	t.Helper()
	setupTestDB(t)
	setupTestSchema(t, "testdata/partition/pdb.xml", partitionTestSchema)
}

// setupTestSchema 用 genddl 的输出重建测试专用的 schema，结束时删掉：genddl → 生成代码 → 运行时整条链路都走真的。
func setupTestSchema(t *testing.T, schemaFile, schemaName string) {
	t.Helper()
	cmd := exec.Command("go", "run", "../gen/ddl", "-schema", schemaFile, "-base", "empty")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	ddl, err := cmd.Output()
	if err != nil {
		t.Fatalf("genddl: %v\n%s", err, stderr.String())
	}
	pool := active.Load().pool
	drop := "DROP SCHEMA IF EXISTS " + schemaName + " CASCADE"
	t.Cleanup(func() {
		if _, err := active.Load().pool.Exec(context.Background(), drop); err != nil {
			t.Errorf("删除测试 schema 失败: %v", err)
		}
	})
	if _, err := pool.Exec(t.Context(), drop+";\n"+string(ddl)); err != nil {
		t.Fatalf("执行 genddl 的输出失败: %v\n%s", err, ddl)
	}
}

func utc(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

func createPartitions(t *testing.T, from, to time.Time) (created []string) {
	t.Helper()
	if err := WithTx(t.Context(), func(ctx context.Context) error {
		created = ptable.ChatMessageTable.CreatePartitions(ctx, from, to)
		return nil
	}); err != nil {
		t.Fatalf("CreatePartitions: %v", err)
	}
	return created
}

func newMessage(seq int64, at time.Time) *ptable.ChatMessage {
	m := ptable.NewChatMessage()
	m.SetUid(1)
	m.SetNpcId(2)
	m.SetSeq(seq)
	m.SetCreatedAt(at.Unix())
	m.SetFavorEvent(seq%2 == 0)
	return m
}

func seqs(ms []*ptable.ChatMessage) []int64 {
	var out []int64
	for _, m := range ms {
		out = append(out, m.Seq())
	}
	return out
}

// TestCreatePartitions 第一次从 from 那天开始，几个实例同时建时每个分区只建一次、都不报错；之后只建缺的；
// 改了 days 以后已有的不动，新的按新天数接着建。
func TestCreatePartitions(t *testing.T) {
	setupPartitionTable(t)
	day := utc(2026, 12, 22)

	var mu sync.Mutex
	var all []string
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			if err := WithTx(t.Context(), func(ctx context.Context) error {
				created := ptable.ChatMessageTable.CreatePartitions(ctx, day.Add(15*time.Hour), day.AddDate(0, 0, 90))
				mu.Lock()
				defer mu.Unlock()
				all = append(all, created...)
				return nil
			}); err != nil {
				t.Errorf("并发建分区: %v", err)
			}
		})
	}
	wg.Wait()
	if slices.Sort(all); !slices.Equal(all, []string{"chat_message_20261222", "chat_message_20270121", "chat_message_20270220", "chat_message_20270322"}) {
		t.Fatalf("每个分区应该只建一次，实际 %v", all)
	}

	if got := createPartitions(t, day.AddDate(0, 0, 1), day.AddDate(0, 0, 91)); got != nil {
		t.Fatalf("都有了，不应该再建: %v", got)
	}

	// 一个分区的最后一秒和下一个的第一秒各进各的
	next := utc(2027, 1, 21)
	if err := WithTx(t.Context(), func(ctx context.Context) error {
		ptable.ChatMessageTable.InsertAll(ctx, []*ptable.ChatMessage{newMessage(1, next.Add(-time.Second)), newMessage(2, next)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var where string
	if err := active.Load().pool.QueryRow(t.Context(), `SELECT string_agg(seq || ':' || (SELECT relname FROM pg_class WHERE oid = m.tableoid), ',' ORDER BY seq) FROM `+
		partitionTestSchema+`.chat_message m`).Scan(&where); err != nil || where != "1:chat_message_20261222,2:chat_message_20270121" {
		t.Fatalf("行进错了分区: %q %v", where, err)
	}

	weekly := func(from, to time.Time) (created []string, err error) {
		err = WithTx(t.Context(), func(ctx context.Context) error {
			created = dbctx.CreatePartitions(ctx, dbctx.SQLTxFromCtx(ctx, ptable.DBName),
				dbctx.PartitionedTable{Schema: partitionTestSchema, Name: "chat_message", Days: 7}, from, to)
			return nil
		})
		return created, err
	}
	if got, err := weekly(day, utc(2027, 4, 28)); err != nil || !slices.Equal(got, []string{"chat_message_20270421", "chat_message_20270428"}) {
		t.Errorf("改成 7 天以后应该从 4 月 21 日接着建，实际 %v %v", got, err)
	}

	// 人工挂的 DEFAULT 分区：算不出时间段，返回错误
	if _, err := active.Load().pool.Exec(t.Context(), `CREATE TABLE `+partitionTestSchema+`.other PARTITION OF `+partitionTestSchema+`.chat_message DEFAULT`); err != nil {
		t.Fatal(err)
	}
	if _, err := weekly(day, day); err == nil || !strings.Contains(err.Error(), "cannot work with: DEFAULT") {
		t.Errorf("有 DEFAULT 分区应该报错，实际 %v", err)
	}
}

// TestCreatePartitionsDoesNotBlock 别的事务读写着父表、还没结束时，建新分区不用等它，它之后也照样能写。
func TestCreatePartitionsDoesNotBlock(t *testing.T) {
	setupPartitionTable(t)
	createPartitions(t, utc(2026, 12, 1), utc(2026, 12, 1))

	if err := WithTx(t.Context(), func(ctx context.Context) error {
		ptable.ChatMessageTable.Insert(ctx, newMessage(1, utc(2026, 12, 2)))
		// t.Context() 不带事务：这是另一条连接上的另一个事务。被挡住的话会等满 lock_timeout（1s）失败
		if got := createPartitions(t, utc(2027, 1, 1), utc(2027, 1, 1)); len(got) != 1 {
			t.Errorf("应该建一个分区，实际 %v", got)
		}
		ptable.ChatMessageTable.Insert(ctx, newMessage(2, utc(2027, 1, 2)))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestPartitionedTableQueries 查询结果，以及 EXPLAIN 只扫给定范围所在的分区。
func TestPartitionedTableQueries(t *testing.T) {
	setupPartitionTable(t)
	createPartitions(t, utc(2026, 10, 1), utc(2027, 1, 5)) // 10-01、10-31、11-30、12-30
	oct, nov, dec, jan := utc(2026, 10, 5), utc(2026, 11, 5), utc(2026, 12, 5), utc(2027, 1, 5)
	if err := WithTx(t.Context(), func(ctx context.Context) error {
		for i, at := range []time.Time{oct, nov, nov, dec, jan} {
			ptable.ChatMessageTable.Insert(ctx, newMessage(int64(i+1), at))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	useLogger(t, slog.New(slog.NewTextHandler(&buf, nil)))
	from, to := nov.Unix(), dec.Unix()
	table := ptable.ChatMessageTable
	for _, tc := range []struct {
		name  string
		query func(ctx context.Context) []*ptable.ChatMessage
		want  []int64
		scan  []string // EXPLAIN 里应该出现的分区
	}{
		{"BETWEEN 两头都包含", func(ctx context.Context) []*ptable.ChatMessage {
			return table.SelectByUidNpcId(ctx, 1, 2).CreatedAtBetween(from, to).OrderBySeq().List()
		}, []int64{2, 3, 4}, []string{"20261031", "20261130"}},
		{"再加范围、倒序、LIMIT", func(ctx context.Context) []*ptable.ChatMessage {
			return table.SelectByUidNpcId(ctx, 1, 2).CreatedAtBetween(from, to).WhereSeq("<", 4).OrderBySeq().Desc().Limit(1).List()
		}, []int64{3}, []string{"20261031", "20261130"}},
		{"按分区列排", func(ctx context.Context) []*ptable.ChatMessage {
			return table.SelectByUid(ctx, 1).CreatedAtBetween(from, jan.Unix()).OrderByCreatedAt().Desc().List()
		}, []int64{5, 4, 3, 2}, []string{"20261031", "20261130", "20261230"}},
		{"索引不含分区列", func(ctx context.Context) []*ptable.ChatMessage {
			return table.ListByNpcId(ctx, 2, to, to)
		}, []int64{4}, []string{"20261130"}},
		{"部分索引", func(ctx context.Context) []*ptable.ChatMessage {
			return table.ListFavorEventByUid(ctx, 1, from, from)
		}, []int64{2}, []string{"20261031"}},
		{"索引含分区列", func(ctx context.Context) []*ptable.ChatMessage {
			return table.ListByUidCreatedAt(ctx, 1, oct.Unix())
		}, []int64{1}, []string{"20261001"}},
		{"主键", func(ctx context.Context) []*ptable.ChatMessage {
			return []*ptable.ChatMessage{table.GetByUidNpcIdSeqCreatedAt(ctx, 1, 2, 5, jan.Unix())}
		}, []int64{5}, []string{"20261230"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf.Reset()
			var got []int64
			if err := Query(t.Context(), func(ctx context.Context) error {
				got = seqs(tc.query(ctx))
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("期望 %v，实际 %v", tc.want, got)
			}
			if plan := explainLogged(t, buf.String()); !slices.Equal(plan, tc.scan) {
				t.Fatalf("应该只扫分区 %v，实际 %v", tc.scan, plan)
			}
		})
	}
}

// explainLogged 从 SQL 日志里取出刚执行的那条查询（参数已经换成字面量），EXPLAIN 它，返回计划里扫到的分区的日期。
func explainLogged(t *testing.T, log string) []string {
	t.Helper()
	m := regexp.MustCompile(`stmt="\[(SELECT (?:[^"\\]|\\.)*);\]"`).FindStringSubmatch(log)
	if m == nil {
		t.Fatalf("日志里没有查询: %s", log)
	}
	rows, err := active.Load().pool.Query(t.Context(), "EXPLAIN "+strings.ReplaceAll(m[1], `\"`, `"`))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var days []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		for _, p := range regexp.MustCompile(` on chat_message_(\d{8})\b`).FindAllStringSubmatch(line, -1) {
			days = append(days, p[1])
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(days)
	return slices.Compact(days)
}

// TestPartitionedTableAppendOnly 插入过的、查出来的行不能改、不能再插；没有分区的时间写不进去；回滚后对象能重新插入。
func TestPartitionedTableAppendOnly(t *testing.T) {
	setupPartitionTable(t)
	createPartitions(t, utc(2026, 12, 1), utc(2026, 12, 1))
	table, at := ptable.ChatMessageTable, utc(2026, 12, 5)

	// 没有分区：23514，事务回滚
	missing := newMessage(1, utc(2027, 3, 1))
	err := WithTx(t.Context(), func(ctx context.Context) error {
		table.Insert(ctx, missing)
		return nil
	})
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != "23514" {
		t.Fatalf("没有分区应该返回 23514，实际 %v", err)
	}
	missing.SetCreatedAt(at.Unix()) // 插入失败、回滚了，还是新对象，可以改

	// 业务返回错误：插入过的对象恢复成新对象，能改、能重新插入
	m, boom := newMessage(2, at), errors.New("boom")
	if err := WithTx(t.Context(), func(ctx context.Context) error {
		table.Insert(ctx, m)
		return boom
	}); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if err := WithTx(t.Context(), func(ctx context.Context) error {
		m.SetContent("again")
		table.Insert(ctx, m)
		table.Insert(ctx, missing)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	for name, fn := range map[string]func(ctx context.Context){
		"改插入过的": func(context.Context) { m.SetContent("x") },
		"再插一次":  func(ctx context.Context) { table.Insert(ctx, m) },
		"改查出来的": func(ctx context.Context) { table.ListByUidCreatedAt(ctx, 1, at.Unix())[0].SetContent("x") },
	} {
		if got := catchPanic(t, func() {
			_ = WithTx(t.Context(), func(ctx context.Context) error { fn(ctx); return nil })
		}); !strings.Contains(got, "chat_message") {
			t.Errorf("%s 应该 panic，实际 %q", name, got)
		}
	}

	if err := Query(t.Context(), func(ctx context.Context) error {
		if got := table.GetByUidNpcIdSeqCreatedAt(ctx, 1, 2, 2, at.Unix()); got == nil || got.Content() != "again" {
			t.Errorf("库里应该是重新插入的那条，实际 %+v", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestPartitionedTableInsertAll 几行一次往返插入；一行出错全部回滚，对象恢复成新的；重复、插入过的对象 panic。
func TestPartitionedTableInsertAll(t *testing.T) {
	setupPartitionTable(t)
	createPartitions(t, utc(2026, 11, 1), utc(2026, 12, 1))
	table, at := ptable.ChatMessageTable, utc(2026, 12, 5)
	insertAll := func(ms ...*ptable.ChatMessage) error {
		return WithTx(t.Context(), func(ctx context.Context) error { table.InsertAll(ctx, ms); return nil })
	}
	stored := func() (got []int64) {
		if err := Query(t.Context(), func(ctx context.Context) error {
			got = seqs(table.SelectByUid(ctx, 1).CreatedAtBetween(utc(2026, 11, 1).Unix(), utc(2026, 12, 31).Unix()).OrderByCreatedAt().List())
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return got
	}

	// 第 2 行没有分区：错误里写着第几行，一行都没进去
	first, bad := newMessage(1, utc(2026, 11, 5)), newMessage(2, utc(2027, 3, 1))
	err := insertAll(first, bad, newMessage(3, at))
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != "23514" || !strings.Contains(err.Error(), "row 2 of 3") {
		t.Fatalf("应该返回第 2 行的 23514，实际 %v", err)
	}

	for name, ms := range map[string][]*ptable.ChatMessage{"重复": {first, first}, "隔一个重复": {first, bad, first}} {
		if got := catchPanic(t, func() { _ = insertAll(ms...) }); !strings.Contains(got, "InsertAll only accepts") {
			t.Errorf("%s 应该 panic，实际 %q", name, got)
		}
	}
	if got := stored(); len(got) != 0 {
		t.Fatalf("失败的都应该回滚，实际 %v", got)
	}

	// 回滚后还是新对象：能改、能重新插入。日志里只有一个 Batch
	bad.SetCreatedAt(at.Unix())
	var buf bytes.Buffer
	useLogger(t, slog.New(slog.NewTextHandler(&buf, nil)))
	if err := insertAll(first, bad); err != nil {
		t.Fatal(err)
	}
	if log := buf.String(); strings.Count(log, "\n") != 1 || !strings.Contains(log, "count=2") {
		t.Errorf("应该是一次往返，实际:\n%s", log)
	}
	if got := stored(); !slices.Equal(got, []int64{1, 2}) {
		t.Errorf("应该插入两行，实际 %v", got)
	}
	if got := catchPanic(t, func() { _ = insertAll(first) }); !strings.Contains(got, "InsertAll only accepts") {
		t.Errorf("插入过的应该 panic，实际 %q", got)
	}
	buf.Reset()
	if err := insertAll(); err != nil || buf.Len() != 0 {
		t.Errorf("空的什么都不做，实际 %v:\n%s", err, buf.String())
	}
}

// TestPartitionedTableRejectsWrongUnit 查询时分区列传成毫秒：每一种查询都当场 panic，而不是返回空结果。
func TestPartitionedTableRejectsWrongUnit(t *testing.T) {
	setupTestDB(t)
	table, ms := ptable.ChatMessageTable, time.Now().UnixMilli()
	for name, fn := range map[string]func(ctx context.Context){
		"Between": func(ctx context.Context) { table.SelectByUid(ctx, 1).CreatedAtBetween(0, ms) },
		"索引不含分区列": func(ctx context.Context) { table.ListByNpcId(ctx, 2, 0, ms) },
		"部分索引":    func(ctx context.Context) { table.ListFavorEventByUid(ctx, 1, 0, ms) },
		"索引含分区列":  func(ctx context.Context) { table.ListByUidCreatedAt(ctx, 1, ms) },
		"主键":      func(ctx context.Context) { table.GetByUidNpcIdSeqCreatedAt(ctx, 1, 2, 3, ms) },
	} {
		if got := catchPanic(t, func() {
			_ = Query(t.Context(), func(ctx context.Context) error { fn(ctx); return nil })
		}); !strings.Contains(got, "is not unix seconds") {
			t.Errorf("%s 应该 panic，实际 %q", name, got)
		}
	}
}

// TestPartitionMisuseDoesNotCompile 分区表的查询没给分区列范围、修改、扫全表都编不过。
func TestPartitionMisuseDoesNotCompile(t *testing.T) {
	out, err := exec.Command("go", "build", "-gcflags=-e", "./testdata/partition/misuse").CombinedOutput()
	if err == nil {
		t.Fatal("testdata/partition/misuse 应该编不过")
	}
	want := []string{
		"misuse.go:12:.*SelectByUidNpcId\\(ctx, 1, 2\\).WhereSeq undefined",
		"misuse.go:13:.*SelectByUidNpcId\\(ctx, 1, 2\\).OrderBySeq undefined",
		"misuse.go:14:.*not enough arguments in call to ptable.ChatMessageTable.ListByNpcId",
		"misuse.go:15:.*WhereCreatedAt undefined",
		"misuse.go:16:.*m.Delete undefined",
		"misuse.go:17:.*GetAll undefined",
	}
	for _, w := range want {
		if !regexp.MustCompile(w).Match(out) {
			t.Errorf("应该有 %q", w)
		}
	}
	if n := bytes.Count(out, []byte("misuse.go:")); n != len(want) {
		t.Errorf("期望 %d 个编译错误，实际 %d 个", len(want), n)
	}
	if t.Failed() {
		t.Logf("go build 的输出:\n%s", out)
	}
}
