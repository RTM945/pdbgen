// Package misuse 是故意写错的分区表用法，TestPartitionMisuseDoesNotCompile 编译它、核对每一行的编译错误。
// 在 testdata 里，go build ./... 不会碰它。改了这里的行要同步改测试里的行号（第 12 行起，一行一个）。
package misuse

import (
	"context"

	"pdbgen/dbpool/testdata/partition/ptable"
)

func misuse(ctx context.Context, m *ptable.ChatMessage) {
	_ = ptable.ChatMessageTable.SelectByUidNpcId(ctx, 1, 2).WhereSeq(">", 3)                      // 没给分区列的范围
	_ = ptable.ChatMessageTable.SelectByUidNpcId(ctx, 1, 2).OrderBySeq()                          // 同上
	_ = ptable.ChatMessageTable.ListByNpcId(ctx, 2)                                               // 同上
	_ = ptable.ChatMessageTable.SelectByUid(ctx, 1).CreatedAtBetween(1, 2).WhereCreatedAt(">", 1) // 范围给过了
	m.Delete()                                                                                    // 只追加
	_ = ptable.ChatMessageTable.GetAll(ctx)                                                       // 要扫每一个分区
}
