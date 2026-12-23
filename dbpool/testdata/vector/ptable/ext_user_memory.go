package ptable

import (
	"context"

	"pdbgen/dbctx"
)

// Nearest 返回 uid 的记忆里和 vec 余弦距离最近的 n 条。最近邻查询不生成，照这个样子手写。
func (userMemory) Nearest(ctx context.Context, uid int64, vec []float32, n int) []*UserMemory {
	const query = "SELECT " + selectColumnsUserMemory + ` FROM "pdbgen_vector_test"."user_memory" WHERE "uid" = $1 ORDER BY "embedding" <=> $2 LIMIT $3`
	return dbctx.QueryList(ctx, dbctx.ReaderFromCtx(ctx, DBName), query, scanUserMemory, uid, dbctx.NewVector(vec), n)
}
