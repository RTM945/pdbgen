// Package selectmisuse 是故意写错的 Select 链，TestSelectMisuseDoesNotCompile 编译它、核对每一行的编译错误。
// 在 testdata 里，go build ./... 和 go vet ./... 不会碰它。改了这里的行要同步改测试里的行号（第 12 行起，一行一个）。
package selectmisuse

import (
	"context"

	"pdbgen/ptable"
)

func misuse(ctx context.Context, uid, big int64) {
	_ = ptable.UserMailTable.SelectByUid(ctx, uid).WhereState("=", 1)                // state 不在索引里
	_ = ptable.UserMailTable.SelectByUid(ctx, uid).WhereConfId(">", 2).OrderById()   // 范围在 conf_id 上却按 id 排
	_ = ptable.UserMailTable.SelectByUid(ctx, uid).WhereConfId(">", big)             // int64 给 int32 列
	_ = ptable.UserMailTable.SelectByUid(ctx, uid).OrderByConfId().Limit(3).First()  // Limit 之后没有 First
	_ = ptable.UserMailTable.SelectByUid(ctx, uid).OrderByConfId().Desc().Desc()     // Desc 两次
	_ = ptable.UserMailTable.Select(ctx).WhereId(">", 1).List()                      // 没写 OrderBy
	_ = ptable.UserMailTable.Select(ctx).WhereId(">", 1).AndId("<", 9).AndId("<", 8) // 第三个条件
	_ = ptable.UserMailTable.Select(ctx).WhereConfId(">", 2)                         // conf_id 前面要先定 uid
	_ = ptable.UserRedEnvelopeTable.SelectByUidActId(ctx, uid, 1)                    // 唯一索引的等值查询用 GetByUidActId
	_ = ptable.UserMailTable.SelectByUid(ctx, uid).WhereConfId(">", 2).AndId("<", 9) // And 只能在同一列
}
