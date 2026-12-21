package dbctx

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// SelectTable 是一张表给 Select 链用的静态信息，生成代码里每张表一个。
type SelectTable[R Flusher] struct {
	Table  string // 表名：身份表、CheckPredicate、报错用
	DBName string
	Head   string // SELECT <全部列> FROM <表>
	PK     string // 主键列，已加引号：排序列有相同值时按它排
	Scan   func(Scanner) (R, error)
}

// Select 是生成的 Select / SelectByXxx 链一路传下去的查询：入口给的等值条件，排序列上最多两个范围条件。
// 能接哪一步由生成的类型决定（只有索引支撑的写法编得过），这里只拼 SQL、查编译期查不出来的运算符。
// 值类型，每一步返回副本，同一个前缀可以分出几条查询。ctx 从 Select(ctx) 带到 List / First，链只活在一个表达式里。
type Select[R Flusher] struct {
	ctx     context.Context
	table   *SelectTable[R]
	where   string // 等值条件，$1 起编号；没有为空
	args    []any  // 等值条件的参数
	columns uint64 // 给 CheckPredicate 的 dirty 位：等值列和排序列，主键不算
	column  string // 范围条件和排序的列，已加引号

	lowerOp, upperOp string // "" / ">" / ">="，"" / "<" / "<="
	lower, upper     any
}

// NewSelect 给生成的 Select / SelectByXxx 用：where 是等值条件（$1 起编号），columns 是这些列的 dirty 位。
func NewSelect[R Flusher](ctx context.Context, table *SelectTable[R], where string, columns uint64, args ...any) Select[R] {
	return Select[R]{ctx: ctx, table: table, where: where, args: args, columns: columns}
}

// Where 给生成的 Where<列> 用：在 column 上加第一个范围条件。
func (s Select[R]) Where(column string, columnBit uint64, op string, v any) Select[R] {
	s.column, s.columns = column, s.columns|columnBit
	return s.bound("Where", op, v)
}

// And 给生成的 And<列> 用：在 Where 的那一列上加第二个条件，必须在另一边（一个下界、一个上界）。
func (s Select[R]) And(op string, v any) Select[R] { return s.bound("And", op, v) }

// bound 记下一个范围条件。运算符是运行时的字符串，编译期查不出来：写错的当场 panic，
// 而不是拼出一条意思不对的 SQL。
func (s Select[R]) bound(step, op string, v any) Select[R] {
	switch op {
	case ">", ">=":
		if s.lowerOp != "" {
			panic(fmt.Sprintf("pdbgen: %s: %s 已经有下界 %s %v，%s 不能再加 %s %v（一个下界、一个上界）",
				s.table.Table, s.column, s.lowerOp, s.lower, step, op, v))
		}
		s.lowerOp, s.lower = op, v
	case "<", "<=":
		if s.upperOp != "" {
			panic(fmt.Sprintf("pdbgen: %s: %s 已经有上界 %s %v，%s 不能再加 %s %v（一个下界、一个上界）",
				s.table.Table, s.column, s.upperOp, s.upper, step, op, v))
		}
		s.upperOp, s.upper = op, v
	default:
		panic(fmt.Sprintf("pdbgen: %s: %s 的运算符只能是 >、>=、<、<=，实际 %q（等值条件写在 SelectByXxx 的参数里）",
			s.table.Table, step, op))
	}
	return s
}

// OrderBy 给生成的 OrderBy<列> 用：按 column 排序，之后接 Desc / Limit / List / First。
func (s Select[R]) OrderBy(column string, columnBit uint64) Ordered[R] {
	s.column, s.columns = column, s.columns|columnBit
	return Ordered[R]{s: s}
}

// Ordered 是 OrderBy<列> 之后的查询：ORDER BY <列>, <主键>。
type Ordered[R Flusher] struct {
	s    Select[R]
	desc bool
}

// Desc 改成倒序：ORDER BY <列> DESC, <主键> DESC。
func (o Ordered[R]) Desc() Descending[R] {
	o.desc = true
	return Descending[R]{o}
}

// Limit 最多返回 n 行（LIMIT n），n 必须大于 0。之后只能 List。
func (o Ordered[R]) Limit(n int) Limited[R] { return Limited[R]{o, checkLimit(o.s.table.Table, n)} }

// List 执行查询，返回全部行。
func (o Ordered[R]) List() []R { return o.run(0) }

// First 加 LIMIT 1 执行查询，返回第一行；查不到返回 nil。
func (o Ordered[R]) First() R {
	var zero R
	if rows := o.run(1); len(rows) > 0 {
		return rows[0]
	}
	return zero
}

// Descending 是 Desc 之后的查询。
type Descending[R Flusher] struct{ o Ordered[R] }

// Limit 同 Ordered.Limit。
func (d Descending[R]) Limit(n int) Limited[R] { return d.o.Limit(n) }

// List 同 Ordered.List。
func (d Descending[R]) List() []R { return d.o.List() }

// First 同 Ordered.First。
func (d Descending[R]) First() R { return d.o.First() }

// Limited 是 Limit 之后的查询，只能 List：First 自己就是 LIMIT 1。
type Limited[R Flusher] struct {
	o Ordered[R]
	n int
}

// List 执行查询，最多返回 n 行。
func (l Limited[R]) List() []R { return l.o.run(l.n) }

func checkLimit(table string, n int) int {
	if n <= 0 {
		panic(fmt.Sprintf("pdbgen: %s: Limit(%d)：n 必须大于 0；不限行数就不写 Limit", table, n))
	}
	return n
}

// run 执行查询，limit 为 0 表示不限。
func (o Ordered[R]) run(limit int) []R {
	s := o.s
	q := ReaderFromCtx(s.ctx, s.table.DBName)
	if s.columns != 0 {
		CheckPredicate(s.ctx, s.table.Table, s.columns)
	}
	if limit > 0 {
		CheckNoPendingDelete(s.ctx, s.table.Table)
	}
	query, args := o.query(limit)
	return QueryList(s.ctx, q, query, s.table.Scan, args...)
}

// query 拼出整条 SELECT：等值条件在前，范围条件、LIMIT 的参数接着编号；排序列不是主键时补主键当第二排序列。
// 列名都来自生成器，运算符只有上面四个，拼出来的 SQL 里没有调用方传进来的文字。
func (o Ordered[R]) query(limit int) (string, []any) {
	s := o.s
	args := slices.Clone(s.args)
	var sb strings.Builder
	sb.WriteString(s.table.Head)
	conds := 0
	cond := func(c string) {
		if conds == 0 {
			sb.WriteString(" WHERE ")
		} else {
			sb.WriteString(" AND ")
		}
		sb.WriteString(c)
		conds++
	}
	param := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	if s.where != "" {
		cond(s.where)
	}
	if s.lowerOp != "" {
		cond(s.column + " " + s.lowerOp + " " + param(s.lower))
	}
	if s.upperOp != "" {
		cond(s.column + " " + s.upperOp + " " + param(s.upper))
	}
	dir := ""
	if o.desc {
		dir = " DESC"
	}
	sb.WriteString(" ORDER BY " + s.column + dir)
	if s.column != s.table.PK {
		sb.WriteString(", " + s.table.PK + dir) // 排序列有相同值时按主键排，结果顺序是确定的
	}
	if limit > 0 {
		sb.WriteString(" LIMIT " + param(limit))
	}
	return sb.String(), args
}

// CheckNoPendingDelete 是带 LIMIT 的查询的守卫：本事务里 table 表有标记了删除、还没落库的行时 panic。
// 删除要到提交前才落库，SELECT 截出来的 n 行里如果有这些行，查询会把它们滤掉，返回不到 n 行，
// 而库里其实还有：调用方拿"少于 n 行"当成"没有下一页"就错了。所以同一事务里，带 LIMIT 的查询要放在删除之前。
func CheckNoPendingDelete(ctx context.Context, table string) {
	txn, ok := TransactionFromCtxOptional(ctx)
	if !ok {
		return
	}
	for _, rec := range txn.Records() {
		if rec.TableName() == table && rec.IsDeleted() {
			panic(fmt.Sprintf(
				"pdbgen: %s id=%d 在本事务里标记了删除、还没落库，不能再带 LIMIT 查 %s"+
					"（删除的行被滤掉后返回不到 LIMIT 行，看起来像是没有下一页）；请把查询挪到删除之前",
				table, rec.Identity(), table,
			))
		}
	}
}
