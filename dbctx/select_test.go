package dbctx

import (
	"context"
	"fmt"
	"reflect"
	"testing"
)

var selectTestTable = &SelectTable[*testRecord]{
	Table: "t",
	Head:  `SELECT "id" FROM "public"."t"`,
	PK:    []string{`"id"`},
}

const selectTestHead = `SELECT "id" FROM "public"."t"`

// byUid 是生成的 SelectByUid(ctx, 7) 拿到的查询。
func byUid() Select[*testRecord] {
	return NewSelect(context.Background(), selectTestTable, `"uid" = $1`, 1, int64(7))
}

// TestSelectQuery 9 种范围组合（下界无 / > / >= × 上界无 / < / <=）各自和 Desc、LIMIT 组合，
// 拼出来的 SQL 和参数逐字符合预期：等值条件的参数在前，范围、LIMIT 的参数接着编号。
func TestSelectQuery(t *testing.T) {
	lowers := []struct{ op, sql string }{{"", ""}, {">", ` AND "seq" > $2`}, {">=", ` AND "seq" >= $2`}}
	uppers := []struct{ op, sql string }{{"", ""}, {"<", ` AND "seq" < $%d`}, {"<=", ` AND "seq" <= $%d`}}
	for _, lo := range lowers {
		for _, hi := range uppers {
			for _, desc := range []bool{false, true} {
				for _, limit := range []int{0, 10} {
					s := byUid()
					args := []any{int64(7)}
					want := selectTestHead + ` WHERE "uid" = $1`
					var bounds []struct{ op string }
					if lo.op != "" {
						bounds = append(bounds, struct{ op string }{lo.op})
						args = append(args, 100+len(bounds))
						want += lo.sql
					}
					if hi.op != "" {
						bounds = append(bounds, struct{ op string }{hi.op})
						args = append(args, 100+len(bounds))
						want += fmt.Sprintf(hi.sql, len(args))
					}
					for i, b := range bounds {
						if i == 0 {
							s = s.Where(`"seq"`, 2, b.op, 101)
						} else {
							s = s.And(b.op, 102)
						}
					}
					o := s.OrderBy(`"seq"`, 2)
					dir := ""
					if desc {
						o, dir = o.Desc(), " DESC"
					}
					want += ` ORDER BY "seq"` + dir + `, "id"` + dir
					if limit > 0 {
						args = append(args, limit)
						want += fmt.Sprintf(" LIMIT $%d", len(args))
					}

					got, gotArgs := o.query(limit)
					if got != want || !reflect.DeepEqual(gotArgs, args) {
						t.Errorf("lower=%q upper=%q desc=%v limit=%d:\n got  %s %v\n want %s %v",
							lo.op, hi.op, desc, limit, got, gotArgs, want, args)
					}
					if o.s.columns != 3 {
						t.Errorf("CheckPredicate 的列应该是等值列和排序列（3），实际 %d", o.s.columns)
					}
				}
			}
		}
	}
}

// TestSelectQueryWithoutEquality 没有等值条件（Select(ctx)）时条件从 WHERE 开始；按主键排序时不再补一个主键。
func TestSelectQueryWithoutEquality(t *testing.T) {
	sel := func() Select[*testRecord] { return NewSelect(context.Background(), selectTestTable, "", 0) }
	cases := []struct {
		o     Ordered[*testRecord]
		limit int
		want  string
		args  []any
	}{
		{sel().OrderBy(`"id"`, 0), 0, selectTestHead + ` ORDER BY "id"`, nil},
		{sel().Where(`"id"`, 0, ">", int64(5)).OrderBy(`"id"`, 0), 3, selectTestHead + ` WHERE "id" > $1 ORDER BY "id" LIMIT $2`, []any{int64(5), 3}},
		{sel().OrderBy(`"id"`, 0).Desc(), 1, selectTestHead + ` ORDER BY "id" DESC LIMIT $1`, []any{1}},
		{sel().Where(`"uid"`, 1, "<=", int64(9)).OrderBy(`"uid"`, 1), 0, selectTestHead + ` WHERE "uid" <= $1 ORDER BY "uid", "id"`, []any{int64(9)}},
	}
	for _, tc := range cases {
		got, args := tc.o.query(tc.limit)
		if got != tc.want || !reflect.DeepEqual(args, tc.args) {
			t.Errorf("\n got  %s %v\n want %s %v", got, args, tc.want, tc.args)
		}
	}
}

// TestSelectBetween 分区列的范围拼在等值条件后面，后面的参数接着编号；复合主键补上排序列以外的各列；
// 同一个前缀分出几条查询时参数不共用。
func TestSelectBetween(t *testing.T) {
	table := &SelectTable[*testRecord]{Table: "t", Head: selectTestHead, PK: []string{`"uid"`, `"seq"`, `"at"`}}
	base := NewSelect(context.Background(), table, `"uid" = $1`, 0, int64(7))
	a, b := base.Between(`"at"`, 100, 200), base.Between(`"at"`, 300, 400)
	got, args := a.Where(`"seq"`, 0, ">", 5).OrderBy(`"seq"`, 0).Desc().query(3)
	want := selectTestHead + ` WHERE "uid" = $1 AND "at" BETWEEN $2 AND $3 AND "seq" > $4 ORDER BY "seq" DESC, "uid" DESC, "at" DESC LIMIT $5`
	if got != want || !reflect.DeepEqual(args, []any{int64(7), int64(100), int64(200), 5, 3}) {
		t.Errorf("\n got  %s %v\n want %s", got, args, want)
	}
	if _, args := b.OrderBy(`"at"`, 0).query(0); !reflect.DeepEqual(args, []any{int64(7), int64(300), int64(400)}) {
		t.Errorf("两条查询共用了参数: %v", args)
	}
	got, _ = NewSelect(context.Background(), table, "", 0).Between(`"at"`, 1, 2).OrderBy(`"at"`, 0).query(0)
	if want := selectTestHead + ` WHERE "at" BETWEEN $1 AND $2 ORDER BY "at", "uid", "seq"`; got != want {
		t.Errorf("\n got  %s\n want %s", got, want)
	}
}

// TestSelectBranches 同一个前缀分出几条查询，互不影响（Select 是值类型，参数切片不共用）。
func TestSelectBranches(t *testing.T) {
	base := byUid().Where(`"seq"`, 2, ">", 1)
	a, _ := base.And("<", 5).OrderBy(`"seq"`, 2).query(0)
	b, bArgs := base.OrderBy(`"seq"`, 2).query(3)
	if want := selectTestHead + ` WHERE "uid" = $1 AND "seq" > $2 AND "seq" < $3 ORDER BY "seq", "id"`; a != want {
		t.Errorf("a:\n got  %s\n want %s", a, want)
	}
	if want := selectTestHead + ` WHERE "uid" = $1 AND "seq" > $2 ORDER BY "seq", "id" LIMIT $3`; b != want || !reflect.DeepEqual(bArgs, []any{int64(7), 1, 3}) {
		t.Errorf("b:\n got  %s %v\n want %s", b, bArgs, want)
	}
}

// TestSelectMisuse 编译期查不出来的写错当场 panic：不认识的运算符（包括 =）、同一边给两次、Limit 不大于 0。
func TestSelectMisuse(t *testing.T) {
	for _, op := range []string{"=", "<>", "!=", "> ", "gt", ""} {
		mustPanic(t, "must be >, >=, < or <=", func() { byUid().Where(`"seq"`, 2, op, 1) })
		mustPanic(t, "must be >, >=, < or <=", func() { byUid().Where(`"seq"`, 2, ">", 1).And(op, 2) })
	}
	mustPanic(t, "already has a lower bound", func() { byUid().Where(`"seq"`, 2, ">", 1).And(">=", 2) })
	mustPanic(t, "already has an upper bound", func() { byUid().Where(`"seq"`, 2, "<", 1).And("<=", 2) })
	mustPanic(t, "n must be greater than 0", func() { byUid().OrderBy(`"seq"`, 2).Limit(0) })
	mustPanic(t, "n must be greater than 0", func() { byUid().OrderBy(`"seq"`, 2).Desc().Limit(-1) })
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
