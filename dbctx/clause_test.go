package dbctx

import (
	"context"
	"fmt"
	"reflect"
	"testing"
)

const (
	clauseHead  = `SELECT "id" FROM "public"."t"`
	clauseWhere = `"uid" = $1`
	clauseCol   = `"seq"`
	clausePK    = `"id"`
)

// TestClauseQuery 9 种边界组合（下界无 / > / >= × 上界无 / < / <=）各自和 Desc、Limit 组合，
// 拼出来的 SQL 和参数逐字符合预期：等值条件的参数在前，边界、LIMIT 的参数接着编号。
func TestClauseQuery(t *testing.T) {
	lowers := []struct{ op, sql string }{{"", ""}, {">", ` AND "seq" > $2`}, {">=", ` AND "seq" >= $2`}}
	uppers := []struct{ op, sql string }{{"", ""}, {"<", ` AND "seq" < $%d`}, {"<=", ` AND "seq" <= $%d`}}
	for _, lo := range lowers {
		for _, hi := range uppers {
			for _, desc := range []bool{false, true} {
				for _, limit := range []int{0, 10} {
					var c Clause[int64]
					args := []any{int64(7)}
					want := clauseHead + " WHERE " + clauseWhere
					if lo.op != "" {
						c = c.And(lo.op, 100)
						args = append(args, int64(100))
						want += lo.sql
					}
					if hi.op != "" {
						c = c.And(hi.op, 200)
						args = append(args, int64(200))
						want += fmt.Sprintf(hi.sql, len(args))
					}
					dir := ""
					if desc {
						c, dir = c.Desc(), " DESC"
					}
					want += ` ORDER BY "seq"` + dir + `, "id"` + dir
					if limit > 0 {
						c = c.Limit(limit)
						args = append(args, limit)
						want += fmt.Sprintf(" LIMIT $%d", len(args))
					}

					got, gotArgs := c.Query(clauseHead, clauseWhere, clauseCol, clausePK, int64(7))
					if got != want || !reflect.DeepEqual(gotArgs, args) {
						t.Errorf("lower=%q upper=%q desc=%v limit=%d:\n got  %s %v\n want %s %v",
							lo.op, hi.op, desc, limit, got, gotArgs, want, args)
					}
					if c.HasLimit() != (limit > 0) {
						t.Errorf("HasLimit() = %v，limit=%d", c.HasLimit(), limit)
					}
				}
			}
		}
	}
}

// TestClauseQueryWithoutEquality 没有等值条件（主键、单列索引）时，条件从 WHERE 开始；
// 按主键排序时不再重复补一个主键。
func TestClauseQueryWithoutEquality(t *testing.T) {
	cases := []struct {
		c      Clause[int64]
		column string
		want   string
		args   []any
	}{
		{Clause[int64]{}, clausePK, clauseHead + ` ORDER BY "id"`, nil},
		{Where(">", int64(5)).Limit(3), clausePK, clauseHead + ` WHERE "id" > $1 ORDER BY "id" LIMIT $2`, []any{int64(5), 3}},
		{Desc[int64]().Limit(2), clausePK, clauseHead + ` ORDER BY "id" DESC LIMIT $1`, []any{2}},
		{Where("<=", int64(9)), `"uid"`, clauseHead + ` WHERE "uid" <= $1 ORDER BY "uid", "id"`, []any{int64(9)}},
		{Limit[int64](4), `"uid"`, clauseHead + ` ORDER BY "uid", "id" LIMIT $1`, []any{4}},
	}
	for _, tc := range cases {
		got, args := tc.c.Query(clauseHead, "", tc.column, clausePK)
		if got != tc.want || !reflect.DeepEqual(args, tc.args) {
			t.Errorf("\n got  %s %v\n want %s %v", got, args, tc.want, tc.args)
		}
	}
}

// TestClauseParamTypes 参数的类型就是列的类型（int32 列传 int32），不被转成 int64。
func TestClauseParamTypes(t *testing.T) {
	_, args := Where(">=", int32(3)).And("<", 8).Query(clauseHead, "", `"n"`, clausePK)
	if !reflect.DeepEqual(args, []any{int32(3), int32(8)}) {
		t.Fatalf("参数类型不对: %#v", args)
	}
}

// TestClauseMisuse 写错的条件当场 panic：不认识的运算符、重复的上下界、Limit 不大于 0。
func TestClauseMisuse(t *testing.T) {
	for _, op := range []string{"=", "<>", "!=", "> ", "gt", ""} {
		mustPanic(t, "运算符只能是", func() { Where(op, int64(1)) })
	}
	mustPanic(t, "已经有下界", func() { Where(">", int64(1)).And(">=", 2) })
	mustPanic(t, "已经有上界", func() { Where("<", int64(1)).And("<=", 2) })
	mustPanic(t, "n 必须大于 0", func() { Limit[int64](0) })
	mustPanic(t, "n 必须大于 0", func() { Desc[int64]().Limit(-1) })
}

// TestCheckNoPendingDelete 同一张表有标记了删除、还没落库的行时 panic，其他情况放行。
func TestCheckNoPendingDelete(t *testing.T) {
	ctx := WithTransaction(context.Background(), newTestTransaction(
		&testRecord{table: "mail", id: 1, deleted: true},
		&testRecord{table: "red", id: 2, dirty: 1},
	))

	mustPanic(t, "mail id=1", func() { CheckNoPendingDelete(ctx, "mail") })

	CheckNoPendingDelete(ctx, "red")                   // 改了但没删
	CheckNoPendingDelete(ctx, "other")                 // 别的表
	CheckNoPendingDelete(context.Background(), "mail") // 不在事务里
}
