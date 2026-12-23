package dbpool

import (
	"context"
	"errors"
	"strings"
	"testing"

	"pdbgen/dbpool/testdata/vector/ptable"
)

// setupVectorTable 建 testdata/vector/pdb.xml 的表。库里没装 pgvector 时跳过，设了 PDBGEN_REQUIRE_DB 也一样：
// 装扩展要超级用户，pdb.xml 里的账号做不了。
func setupVectorTable(t *testing.T) {
	t.Helper()
	setupTestDB(t)
	var installed bool
	if err := active.Load().pool.QueryRow(t.Context(), "SELECT to_regtype('vector') IS NOT NULL").Scan(&installed); err != nil {
		t.Fatal(err)
	}
	if !installed {
		t.Skip("跳过向量列的集成测试：库里没有装 pgvector（超级用户执行 CREATE EXTENSION vector）")
	}
	setupTestSchema(t, "testdata/vector/pdb.xml", `"pdbgen_vector_test"`)
}

func newMemory(text string, vec ...float32) *ptable.UserMemory {
	m := ptable.NewUserMemory()
	m.SetUid(1)
	m.SetText(text)
	m.SetEmbedding(vec)
	return m
}

// TestVectorColumn 向量列插入、修改、回滚，手写的最近邻查询在事务里和 Query 里都查得对。
func TestVectorColumn(t *testing.T) {
	setupVectorTable(t)
	table := ptable.UserMemoryTable
	nearest := func(vec ...float32) (texts string) {
		t.Helper()
		if err := Query(t.Context(), func(ctx context.Context) error {
			for _, m := range table.Nearest(ctx, 1, vec, 2) {
				texts += m.Text()
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return texts
	}

	var id int64
	if err := WithTx(t.Context(), func(ctx context.Context) error {
		a := newMemory("a", 1, 0, 0)
		table.Insert(ctx, a)
		table.Insert(ctx, newMemory("b", 0.6, 0.8, 0))
		table.Insert(ctx, newMemory("c", 0, 0, 1e-7))
		id = a.Id()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := nearest(1, 0.1, 0); got != "ab" {
		t.Fatalf("最近的两条应该是 ab，实际 %s", got)
	}

	// 改向量：查出来的行不带向量，照样能改；回滚的不生效
	boom := errors.New("boom")
	for _, fail := range []error{boom, nil} {
		if err := WithTx(t.Context(), func(ctx context.Context) error {
			table.GetById(ctx, id).SetEmbedding([]float32{0, 0, -1})
			return fail
		}); !errors.Is(err, fail) {
			t.Fatal(err)
		}
		want := "ba"
		if fail != nil {
			want = "ab"
		}
		if got := nearest(1, 0.1, 0); got != want {
			t.Fatalf("回滚=%v：最近的两条应该是 %s，实际 %s", fail != nil, want, got)
		}
	}

	// 只改别的列，向量不动
	if err := WithTx(t.Context(), func(ctx context.Context) error {
		table.GetById(ctx, id).SetText("A")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := nearest(0, 0, -1); !strings.HasPrefix(got, "A") {
		t.Fatalf("改文字不应该动向量，实际 %s", got)
	}
}

// TestVectorMisuse 维数不对、没给向量就插入，当场 panic。
func TestVectorMisuse(t *testing.T) {
	for want, fn := range map[string]func(){
		"needs a vector with 3 dimensions, got 2": func() { newMemory("x", 1, 2) },
		"call SetEmbedding before Insert":         func() { ptable.UserMemoryTable.Insert(t.Context(), ptable.NewUserMemory()) },
	} {
		if got := catchPanic(t, fn); !strings.Contains(got, want) {
			t.Errorf("应该 panic %q，实际 %q", want, got)
		}
	}
}
