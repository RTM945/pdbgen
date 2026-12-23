package main

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"pdbgen/internal/fuzzschema"
	"pdbgen/readxml"
)

func isNoop(ddl string) bool {
	return !strings.Contains(ddl, "CREATE TABLE") && !strings.Contains(ddl, "ALTER TABLE") && !strings.Contains(ddl, "INDEX")
}

// checkDDL 检查一份 schema 生成的 DDL（不连库）：定义没有问题就一定能从空库生成；拿它自己当现有的库，什么都不用做。
func checkDDL(t *testing.T, schema *readxml.Schema) {
	t.Helper()
	ddl, err := generateFrom(schema, &Database{})
	if (err == nil) != (len(readxml.Check(schema)) == 0) {
		t.Fatalf("generateFrom 和 readxml.Check 的结论不一样: %v", err)
	}
	if err != nil {
		return
	}
	db, err := databaseFromSchema(schema, schema.Schema)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := generateFrom(schema, db); err != nil || !isNoop(again) {
		t.Fatalf("库里已经是这个样子，不应该再改: %v\n第一次:\n%s\n第二次:\n%s", err, ddl, again)
	}
}

func randomSchema(seed uint64) *readxml.Schema {
	r := rand.New(rand.NewPCG(seed, 2))
	data := make([]byte, r.IntN(120))
	for i := range data {
		data[i] = byte(r.Uint32())
	}
	return fuzzschema.New(data)
}

// FuzzGenerateDDL 平时只跑种子；长时间跑：
//
//	go test ./gen/ddl -run '^$' -fuzz '^FuzzGenerateDDL$' -fuzztime 60s -fuzzminimizetime 20x
func FuzzGenerateDDL(f *testing.F) {
	for seed := range byte(20) {
		f.Add([]byte{seed, 1, 2, seed, 3, 5, 8, seed, 13, 21})
	}
	f.Fuzz(func(t *testing.T, data []byte) { checkDDL(t, fuzzschema.New(data)) })
}

// firstVersion 是 schema 的"旧版本"：没有索引，除了主键、分区列只有第一列。
func firstVersion(schema *readxml.Schema) *readxml.Schema {
	old := *schema
	old.Beans, old.Tables = slices.Clone(schema.Beans), slices.Clone(schema.Tables)
	for i := range old.Tables {
		old.Tables[i].Indexes = nil
		pk, kept := old.Tables[i].PrimaryKey.Variables(), 0
		old.Beans[i].Variables = slices.DeleteFunc(slices.Clone(old.Beans[i].Variables), func(v readxml.Variable) bool {
			_, vector := readxml.VectorDims(v.Type) // 向量列只能随建表一起建
			if slices.Contains(pk, v.Name) || vector {
				return false
			}
			kept++
			return kept > 1
		})
	}
	return &old
}

// TestRandomDDLRuns 随机的 schema 在真实的 PG 上跑：建出来的和 pdb.xml 一样，再生成一次什么都不用做；
// 从旧版本升上来的结果和直接建的一样。
func TestRandomDDLRuns(t *testing.T) {
	base, err := readxml.LoadSchema("../../internal/example/pdb.xml")
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	conn, err := connect(ctx, base.URL)
	if err != nil {
		if os.Getenv("PDBGEN_REQUIRE_DB") != "" {
			t.Fatal(err)
		}
		t.Skipf("跳过集成测试，连不上 pdb.xml 里的数据库: %v", err)
	}
	defer conn.Close(context.Background())
	var hasVector bool
	if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_extension WHERE extname = 'vector')`).Scan(&hasVector); err != nil {
		t.Fatal(err)
	}

	ran := 0
	for seed := uint64(0); ran < 40; seed++ {
		schema := randomSchema(seed)
		usesVector := slices.ContainsFunc(schema.Beans, func(b readxml.Bean) bool {
			return slices.ContainsFunc(b.Variables, func(v readxml.Variable) bool { return strings.HasPrefix(v.Type, "vector") })
		})
		if len(readxml.Check(schema)) > 0 || usesVector && !hasVector {
			continue
		}
		ran++
		schema.Schema = fmt.Sprintf("pdbgen_ddl_random_%d", time.Now().UnixNano())
		for _, upgrade := range []bool{false, true} {
			if err := runDDL(ctx, conn, schema, upgrade); err != nil {
				t.Errorf("种子 %d，从旧版本升级=%v: %v", seed, upgrade, err)
			}
			if _, err := conn.Exec(ctx, `ROLLBACK; DROP SCHEMA IF EXISTS "`+schema.Schema+`" CASCADE`); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func runDDL(ctx context.Context, conn *pgx.Conn, schema *readxml.Schema, upgrade bool) error {
	apply := func(s *readxml.Schema) error {
		ddl, err := generate(ctx, s, conn)
		if err != nil {
			return err
		}
		if _, err := conn.Exec(ctx, ddl); err != nil {
			return fmt.Errorf("%w\n%s", err, ddl)
		}
		return nil
	}
	if upgrade {
		if err := apply(firstVersion(schema)); err != nil {
			return err
		}
	}
	if err := apply(schema); err != nil {
		return err
	}
	got, err := inspectDatabase(ctx, conn, schema.Schema)
	if err != nil {
		return err
	}
	want, err := databaseFromSchema(schema, schema.Schema)
	if err != nil {
		return err
	}
	if diff := diffTables(want, got); diff != "" {
		return fmt.Errorf("建出来的和 pdb.xml 不一样: %s", diff)
	}
	if ddl, err := generate(ctx, schema, conn); err != nil || !isNoop(ddl) {
		return fmt.Errorf("再生成一次不应该有改动: %v\n%s", err, ddl)
	}
	return nil
}
