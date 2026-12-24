package dbctx

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// PartitionedTable 是一张分区表给 CreatePartitions 用的静态信息，生成代码里每张分区表一个。
type PartitionedTable struct {
	Schema string    // 已加引号："public"
	Name   string    // 不带引号：chat_message。生成器保证是小写 snake_case
	Days   int       // 几天一个分区（pdb.xml 的 interval 换成整天数）
	Start  time.Time // 第一个分区从哪个零点对齐；零值 = 从第一次调用时 from 那天的 UTC 零点开始
}

func (t PartitionedTable) sqlName() string { return t.Schema + `."` + t.Name + `"` }

const daySeconds = 24 * 60 * 60

// span 是一个分区的时间段 [from, to)，unix 秒。
type span struct{ from, to int64 }

// partitionName 是从 from 开始的分区的名字，如 chat_message_20261222：离 from 最近的 UTC 零点那天。
// 分界是 UTC+8 的零点（UTC 前一天 16:00）时，得到的就是当地的日期。只由 from 决定，不看 Start：
// 分界之间至少差一天，所以改了 Start 也不会重名。
func (t PartitionedTable) partitionName(from int64) string {
	return t.Name + "_" + time.Unix(from+daySeconds/2, 0).UTC().Format("20060102")
}

// createSQL 建一个分区：先按父表的列建一张普通表，再挂上去。
// 不用 CREATE TABLE ... PARTITION OF：它要父表的 ACCESS EXCLUSIVE 锁，得等所有正在读写父表的事务结束，
// 等的时候后来的读写也被挡住；ATTACH 只要 SHARE UPDATE EXCLUSIVE，不挡读写。主键、索引由 ATTACH 照父表的建。
func (t PartitionedTable) createSQL(s span) string {
	name := t.Schema + `."` + t.partitionName(s.from) + `"`
	return fmt.Sprintf(`CREATE TABLE %s (LIKE %s INCLUDING DEFAULTS); `+
		`ALTER TABLE %s ATTACH PARTITION %s FOR VALUES FROM (%d) TO (%d)`,
		name, t.sqlName(), t.sqlName(), name, s.from, s.to)
}

// CreatePartitions 是生成的 CreatePartitions 的实现：保证 [from, to] 里的每一秒都有分区，已有的不动，
// 返回新建的分区名。SQL 出错时结束当前的 Procedure（见 abort）。
//
// 平时一个都不缺，只有一次查询，不加锁。有缺的才锁父表：SHARE UPDATE EXCLUSIVE 和自己冲突，几个实例同时建时
// 排队，后到的重新查一遍，看到都有了；它不挡读写，也不占咨询锁的 key。
func CreatePartitions(ctx context.Context, tx SQLTx, t PartitionedTable, from, to time.Time) []string {
	if from.IsZero() || to.IsZero() || to.Before(from) {
		panic(fmt.Sprintf("pdbgen: %s: CreatePartitions got a bad time range: from=%v to=%v", t.Name, from, to))
	}
	missing := func() []span { return t.missing(t.existing(ctx, tx), from.Unix(), to.Unix()) }
	if len(missing()) == 0 {
		return nil
	}
	exec := func(query string) {
		if _, err := tx.Exec(ctx, query); err != nil {
			fail(query, err)
		}
	}
	exec("LOCK TABLE " + t.sqlName() + " IN SHARE UPDATE EXCLUSIVE MODE")
	var created []string
	for _, s := range missing() {
		exec(t.createSQL(s))
		created = append(created, t.partitionName(s.from))
	}
	return created
}

// missing 返回要新建的分区，让 [from, to]（两头都包含）全部被盖住。existing 按时间排好序、互不重叠。
// 每段空着的时间都从旁边已有的分区接着按 Days 切，所以改了 Days 只影响新建的；一个分区都没有时才看 Start。
func (t PartitionedTable) missing(existing []span, from, to int64) []span {
	step := int64(t.Days) * daySeconds
	if len(existing) == 0 {
		origin := from - floorMod(from, daySeconds)
		if !t.Start.IsZero() {
			origin = t.Start.Unix()
		}
		existing = []span{{origin, origin}} // 空的一段，只用来定分界
	}

	var out []span
	// fill 在空着的 [lo, hi) 里建和 [from, to] 有交集的分区，分界是 origin 加减整数个 step，最后一段裁到 hi
	fill := func(origin, lo, hi int64) {
		if lo = max(lo, from); lo >= hi || lo > to {
			return
		}
		for s := lo - floorMod(lo-origin, step); s <= to && s < hi; s += step {
			out = append(out, span{s, min(s+step, hi)})
		}
	}
	fill(existing[0].from, math.MinInt64, existing[0].from)
	for i, s := range existing {
		next := int64(math.MaxInt64)
		if i+1 < len(existing) {
			next = existing[i+1].from
		}
		fill(s.to, s.to, next)
	}
	return out
}

// floorMod 是 a 除以 b 的余数，总在 [0, b) 里。
func floorMod(a, b int64) int64 { return ((a % b) + b) % b }

// existing 从库里读父表现有各分区的时间段，按时间排序。不从分区名推：名字里没有结束时间，改过间隔就分不清。
func (t PartitionedTable) existing(ctx context.Context, tx SQLTx) []span {
	const query = `SELECT pg_get_expr(c.relpartbound, c.oid) FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid WHERE i.inhparent = $1::text::regclass`
	rows, err := tx.Query(ctx, query, t.sqlName())
	if err != nil {
		fail(query, err)
	}
	defer rows.Close()
	var spans []span
	for rows.Next() {
		var bound string
		if err := rows.Scan(&bound); err != nil {
			fail(query, err)
		}
		// CreatePartitions 建的都是这个样子；人工挂的 DEFAULT、MINVALUE / MAXVALUE 不支持
		var s span
		if _, err := fmt.Sscanf(bound, "FOR VALUES FROM ('%d') TO ('%d')", &s.from, &s.to); err != nil {
			fail(query, fmt.Errorf("%s has a partition that CreatePartitions cannot work with: %s", t.Name, bound))
		}
		spans = append(spans, s)
	}
	if err := rows.Err(); err != nil {
		fail(query, err)
	}
	slices.SortFunc(spans, func(a, b span) int { return cmp.Compare(a.from, b.from) })
	return spans
}

// InsertRow 执行分区表的 INSERT（没有自增主键要回填）。SQL 出错时结束当前的 Procedure（见 abort）：
// 那段时间还没有分区时是 SQLSTATE 23514。
func InsertRow(ctx context.Context, tx SQLTx, query string, args ...any) {
	if _, err := tx.Exec(ctx, query, args...); err != nil {
		fail(query, err)
	}
}

// InsertRows 给生成的 InsertAll 用：每行执行一次同一条 INSERT，合成一个 Batch 一次往返发出。
// 任何一行出错就结束当前的 Procedure（见 abort），错误里写着是第几行。
func InsertRows(ctx context.Context, tx SQLTx, query string, rows [][]any) {
	if len(rows) == 0 {
		return
	}
	batch := &pgx.Batch{}
	for _, args := range rows {
		batch.Queue(query, args...)
	}
	br := tx.SendBatch(ctx, batch)
	for i := range rows {
		if _, err := br.Exec(); err != nil {
			_ = br.Close()
			fail(query, fmt.Errorf("row %d of %d: %w", i+1, len(rows), err))
		}
	}
	if err := br.Close(); err != nil {
		fail(query, err)
	}
}

// PanicAppendOnly 是分区表生成代码 SetXxx 的守卫：已经在库里的行不能改。
func PanicAppendOnly(table string) {
	panic("pdbgen: " + table + " is an append-only partitioned table: rows that were inserted or read cannot be changed. To write a new row, create a new object with NewXxx()")
}

// maxUnixSeconds 是 9999-12-31 23:59:59 UTC。现在的毫秒时间戳（1.8e12）、.NET ticks（6e17）都比它大得多。
const maxUnixSeconds = 253402300799

// CheckPartitionRange 是分区表查询的守卫，在执行前检查分区列的范围（等值查询时 from、to 相同）：
// 写反了、大得不可能是 unix 秒（传了毫秒、ticks，或者拿 math.MaxInt64 当"不限"）时 panic。
// 单位传错时数据库不会报错，只是一行都查不到，看起来像没有数据；拿 MaxInt64 当不限则要扫后面所有的分区。
func CheckPartitionRange(table string, from, to int64) {
	switch {
	case max(from, to) > maxUnixSeconds:
		panic(fmt.Sprintf("pdbgen: %s: partition column value %d is not unix seconds (is it milliseconds or ticks? for no upper limit, use the current time)", table, max(from, to)))
	case from > to:
		panic(fmt.Sprintf("pdbgen: %s: partition column range is reversed: from=%d is greater than to=%d", table, from, to))
	}
}

// Between 给生成的 <分区列>Between 用：在 column 上加 BETWEEN from AND to（两头都包含），只扫这段时间所在的分区。
// 拼在等值条件后面，之后的范围条件、排序照常。
// from、to 不对时当场 panic（CheckPartitionRange）。
func (s Select[R]) Between(column string, from, to int64) Select[R] {
	CheckPartitionRange(s.table.Table, from, to)
	n := len(s.args)
	if s.where != "" {
		s.where += " AND "
	}
	s.where += column + " BETWEEN $" + strconv.Itoa(n+1) + " AND $" + strconv.Itoa(n+2)
	s.args = append(slices.Clip(s.args), from, to)
	return s
}
