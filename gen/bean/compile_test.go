package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"pdbgen/readxml"
)

// buildGenerated 编译 schema 生成的代码。生成的文件写在临时目录，用 -overlay 当成本模块里的一个包，仓库里不留东西。
func buildGenerated(t *testing.T, schema *readxml.Schema) (output string, err error) {
	t.Helper()
	files, err := generateAll(schema)
	if err != nil {
		return "", err
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	replace := map[string]string{}
	for name, data := range files {
		file := filepath.Join(dir, name)
		if err := os.WriteFile(file, data, 0o644); err != nil {
			t.Fatal(err)
		}
		replace[filepath.Join(wd, "testdata", "generated", name)] = file
	}
	overlay := filepath.Join(dir, "overlay.json")
	data, err := json.Marshal(map[string]any{"Replace": replace})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(overlay, data, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("go", "build", "-overlay", overlay, "./testdata/generated").CombinedOutput()
	return string(out), err
}

// TestBatchQueryCompiles batch 查询的参数名不和索引里别的列重名，生成的代码编得过；最后一列可以是每一种标量类型。
func TestBatchQueryCompiles(t *testing.T) {
	for _, tc := range []struct {
		index  string // 索引的列，也是这张表的全部列（除了主键 id）
		typ    string // 最后一列的类型，其他列是 int64
		unique bool
		want   string // 生成的方法
	}{
		{index: "uid,confId", typ: "int32", want: "ListByUidConfIds(ctx context.Context, uid int64, confIds []int32)"},
		{index: "tags,tag", typ: "int64", want: "ListByTagsTags(ctx context.Context, tags int64, tagss []int64)"},
		{index: "tags,tag", typ: "string", unique: true, want: "ListByTagsTags(ctx context.Context, tags int64, tagss []string)"},
		{index: "ids,id", typ: "int64", want: "ListByIdsIds(ctx context.Context, ids int64, idss []int64)"},
		{index: "values,value", typ: "int16", want: "ListByValuesValues(ctx context.Context, values int64, valuess []int16)"},
		{index: "tagss,uid,tags,tag", typ: "int8", want: "ListByTagssUidTagsTags(ctx context.Context, tagss int64, uid int64, tags int64, tagsss []int8)"},
		{index: "uid,on", typ: "bool", want: "ListByUidOns(ctx context.Context, uid int64, ons []bool)"},
		{index: "items,list,args", typ: "float32", want: "ListByItemsListArgss(ctx context.Context, items int64, list int64, argss []float32)"},
		{index: "context,string,int64", typ: "float64", want: "ListByContextStringInt64s(ctx context.Context, context int64, string int64, int64s []float64)"},
		{index: "len", typ: "int64", want: "ListByLens(ctx context.Context, lens []int64)"},
	} {
		t.Run(tc.index+" "+tc.typ, func(t *testing.T) {
			t.Parallel()
			cols := readxml.SplitTrimSpace(tc.index)
			var vars []readxml.Variable
			for i, name := range cols {
				typ := "int64"
				if i == len(cols)-1 {
					typ = tc.typ
				}
				if name != "id" {
					vars = append(vars, readxml.Variable{Name: name, Type: typ})
				}
			}
			schema := probeSchema(vars, readxml.Index{Variable: tc.index, Unique: tc.unique, Batch: true})
			mustContain(t, generate(t, schema), tc.want)
			if out, err := buildGenerated(t, schema); err != nil {
				t.Errorf("编不过: %v\n%s", err, out)
			}
		})
	}
}

// TestBatchRejectsBuiltinNames 前面的列名盖住批量查询里用的 len / nil：写文件之前就报错，说清楚哪张表、哪个索引、哪一列、
// 怎么改。不写 batch 时这样的列名没有问题。
func TestBatchRejectsBuiltinNames(t *testing.T) {
	for _, name := range []string{"len", "nil"} {
		vars := []readxml.Variable{{Name: name, Type: "int64"}, {Name: "tag", Type: "int64"}}
		_, err := generateAll(probeSchema(vars, readxml.Index{Variable: name + ",tag", Batch: true}))
		if err == nil {
			t.Fatalf("%s: 应该报错", name)
		}
		mustContain(t, err.Error(), `table "probe"`, "index ("+name+",tag)", `rename column "`+name+`" or remove batch`)
		if out, err := buildGenerated(t, probeSchema(vars, readxml.Index{Variable: name + ",tag"})); err != nil {
			t.Errorf("%s: 没写 batch 应该编得过: %v\n%s", name, err, out)
		}
	}
}
