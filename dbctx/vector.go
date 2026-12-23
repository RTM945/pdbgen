package dbctx

import (
	"database/sql/driver"
	"fmt"
	"strconv"
)

// Vector 是 vector(N) 列的值，存的是 pgvector 的文本写法 [0.1,0.2]，空串表示没给值。
// 不用 []float32：字符串能直接比较，实体的快照（整条结构体拷贝）不会和调用方共用一块内存，发 SQL 也本来就要转成文本。
type Vector string

// NewVector 把 v 转成 SQL 参数，手写的最近邻查询用：... ORDER BY "embedding" <=> $2 LIMIT $3。
func NewVector(v []float32) Vector {
	b := make([]byte, 0, 13*len(v)+2)
	b = append(b, '[')
	for i, x := range v {
		if i > 0 {
			b = append(b, ',')
		}
		b = strconv.AppendFloat(b, float64(x), 'g', -1, 32)
	}
	return Vector(append(b, ']'))
}

// ColumnVector 是生成的 setter 用的 NewVector：维数和列的不一样时 panic。
func ColumnVector(table, column string, dims int, v []float32) Vector {
	if len(v) != dims {
		panic(fmt.Sprintf("pdbgen: %s: column %s needs a vector with %d dimensions, got %d", table, column, dims, len(v)))
	}
	return NewVector(v)
}

// Value 实现 driver.Valuer：按文本发给数据库，参数的类型由 PostgreSQL 按列推出来。
func (v Vector) Value() (driver.Value, error) { return string(v), nil }
