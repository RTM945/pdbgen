package readxml

import (
	"fmt"
	"slices"
	"time"
)

// Partition 是分区表怎么分区。分区列是 int64，存 unix 秒。分区表只追加，插入之后不能改。见 docs/design.md 4.1。
type Partition struct {
	Variable string
	Days     int    // 几天一个分区
	Start    string // 可省，第一个分区从哪天开始对齐，见 StartTime
	Line     int
}

// maxPartitionDays 只用来拦下写错的数（比如写成了秒）。
const maxPartitionDays = 3660

// StartTime 解析 start：2026-01-05 是 UTC 零点，要别的时区就写全 2026-01-05T00:00:00+08:00。没写时返回零值。
func (p *Partition) StartTime() (time.Time, error) {
	if p.Start == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.DateOnly, p.Start)
	if err != nil {
		t, err = time.Parse(time.RFC3339, p.Start)
	}
	if h, m, s := t.Clock(); err != nil || h != 0 || m != 0 || s != 0 {
		return time.Time{}, fmt.Errorf("start=%q must be a date like 2026-01-05, or midnight in a time zone like 2026-01-05T00:00:00+08:00", p.Start)
	}
	return t, nil
}

// Problem 是 CheckPartition 发现的一个问题，Line 是 pdb.xml 的行号。
type Problem struct {
	Line    int
	Message string
}

// CheckPartition 检查分区表（table.Partition 非 nil）的写法，两个生成器共用，所有问题一次返回。
// 主键、唯一索引必须包含分区列是 PostgreSQL 的限制（SQLSTATE 0A000）：唯一性由每个分区各自的索引保证。
func CheckPartition(bean *Bean, table Table) []Problem {
	var problems []Problem
	add := func(line int, format string, args ...any) {
		problems = append(problems, Problem{line, fmt.Sprintf(format, args...)})
	}
	p := table.Partition
	if p.Days < 1 || p.Days > maxPartitionDays {
		add(p.Line, "<partition> days=%d must be between 1 and %d", p.Days, maxPartitionDays)
	}
	if _, err := p.StartTime(); err != nil {
		add(p.Line, "<partition> %v", err)
	}
	types := make(map[string]string, len(bean.Variables))
	for _, v := range bean.Variables {
		types[v.Name] = v.Type
	}
	switch typ, ok := types[p.Variable]; {
	case !ok:
		add(p.Line, "partition column %q is not in the bean", p.Variable)
	case typ != "int64":
		add(p.Line, "partition column %q is %s, but it must be int64 (unix seconds)", p.Variable, typ)
	}
	if table.Lock != "" {
		add(table.Line, "a partitioned table is append-only and its rows cannot be changed; remove lock")
	}

	if pk := table.PrimaryKey; pk != nil {
		columns := pk.Variables()
		if pk.AutoIncrement || pk.Start != 0 || pk.Step != 0 {
			add(pk.Line, "the primary key of a partitioned table cannot auto-increment; remove autoIncrement, start and step")
		}
		for i, name := range columns {
			switch _, ok := types[name]; {
			case !ok:
				add(pk.Line, "primary key column %q is not in the bean", name)
			case slices.Contains(columns[:i], name):
				add(pk.Line, "duplicate primary key column %q", name)
			}
		}
		if !slices.Contains(columns, p.Variable) {
			add(pk.Line, "the primary key of a partitioned table must include the partition column %q (required by PostgreSQL)", p.Variable)
		}
	}
	for _, index := range table.Indexes {
		if index.Unique && !slices.Contains(SplitTrimSpace(index.Variable), p.Variable) {
			add(index.Line, "unique index (%s) of a partitioned table must include the partition column %q (required by PostgreSQL)", index.Variable, p.Variable)
		}
	}
	return problems
}
