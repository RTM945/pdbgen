package dbctx

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// Integer 是 Clause 支持的列类型：生成器只给最后一列是整数的索引生成 ListBy…OrderBy…。
type Integer interface {
	~int64 | ~int32 | ~int16 | ~int8
}

// Clause 是生成的 ListBy<等值列>OrderBy<列> 方法里，排序那一列的条件、排序方向和行数上限，
// 用词照 SQL：dbctx.Where(">", since).And("<=", end).Desc().Limit(n)。
// 零值表示没有条件、升序、不限行数。值类型，每个方法返回改过的副本。
type Clause[T Integer] struct {
	lowerOp, upperOp string // "" / ">" / ">="，"" / "<" / "<="
	lower, upper     T
	desc             bool
	limit            int // 0 表示不限
}

// Where 返回只有一个条件的 Clause：AND <列> op v。op 只能是 >、>=、<、<=（等值查询用 ListByXxx / GetByXxx）。
func Where[T Integer](op string, v T) Clause[T] { return Clause[T]{}.And(op, v) }

// Desc 返回没有条件、倒序的 Clause：ORDER BY <列> DESC, id DESC。
func Desc[T Integer]() Clause[T] { return Clause[T]{desc: true} }

// Limit 返回没有条件、升序、最多 n 行的 Clause。
func Limit[T Integer](n int) Clause[T] { return Clause[T]{}.Limit(n) }

// And 再加一个条件。最多一个下界（> / >=）和一个上界（< / <=），重复给、运算符不认识都 panic：
// 写错的条件当场失败，而不是拼出一条意思不对的 SQL。
func (c Clause[T]) And(op string, v T) Clause[T] {
	switch op {
	case ">", ">=":
		if c.lowerOp != "" {
			panic(fmt.Sprintf("pdbgen: dbctx.Clause 已经有下界 %s %v，不能再加 %s %v", c.lowerOp, c.lower, op, v))
		}
		c.lowerOp, c.lower = op, v
	case "<", "<=":
		if c.upperOp != "" {
			panic(fmt.Sprintf("pdbgen: dbctx.Clause 已经有上界 %s %v，不能再加 %s %v", c.upperOp, c.upper, op, v))
		}
		c.upperOp, c.upper = op, v
	default:
		panic(fmt.Sprintf("pdbgen: dbctx.Where / And 的运算符只能是 >、>=、<、<=，实际 %q（等值查询用 ListByXxx / GetByXxx）", op))
	}
	return c
}

// Desc 改成倒序：ORDER BY <列> DESC, id DESC。
func (c Clause[T]) Desc() Clause[T] {
	c.desc = true
	return c
}

// Limit 最多返回 n 行（LIMIT n），n 必须大于 0。
func (c Clause[T]) Limit(n int) Clause[T] {
	if n <= 0 {
		panic(fmt.Sprintf("pdbgen: dbctx.Clause.Limit(%d)：n 必须大于 0；不限行数就不调 Limit", n))
	}
	c.limit = n
	return c
}

// HasLimit 报告是否带 LIMIT。带的话生成代码先调 CheckNoPendingDelete。
func (c Clause[T]) HasLimit() bool { return c.limit > 0 }

// Query 拼出生成代码要执行的整条 SELECT：head 是 SELECT ... FROM 表，where 是等值条件（$1 起编号，可以为空），
// column 是排序列、pk 是主键列（都已加引号），args 是等值条件的参数。Clause 的参数接着往后编号。
// 列名都来自生成器，运算符只有上面四个，拼出来的 SQL 没有调用方传进来的文字。
func (c Clause[T]) Query(head, where, column, pk string, args ...any) (string, []any) {
	var sb strings.Builder
	sb.WriteString(head)
	conds := 0
	cond := func(s string) {
		if conds == 0 {
			sb.WriteString(" WHERE ")
		} else {
			sb.WriteString(" AND ")
		}
		sb.WriteString(s)
		conds++
	}
	param := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	if where != "" {
		cond(where)
	}
	if c.lowerOp != "" {
		cond(column + " " + c.lowerOp + " " + param(c.lower))
	}
	if c.upperOp != "" {
		cond(column + " " + c.upperOp + " " + param(c.upper))
	}
	dir := ""
	if c.desc {
		dir = " DESC"
	}
	sb.WriteString(" ORDER BY " + column + dir)
	if column != pk {
		sb.WriteString(", " + pk + dir) // 排序列有相同值时按主键排，结果顺序是确定的
	}
	if c.limit > 0 {
		sb.WriteString(" LIMIT " + param(c.limit))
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
