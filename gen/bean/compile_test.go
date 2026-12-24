package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

// TestBatchQueryCompiles batch 查询的参数名不和索引里别的列、函数体里用的函数和常量重名，生成的代码编得过；
// 最后一列可以是每一种标量类型。
func TestBatchQueryCompiles(t *testing.T) {
	for _, tc := range []struct {
		index  string // 索引的列，也是这张表的全部列（除了主键 id）
		typ    string // 最后一列的类型，其他列是 int64
		unique bool
		bean   string // 不写是 Probe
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

		// 加 s 之后正好是 scanProbes、selectColumnsProbes、dirtyProbesXs：函数体要用它们
		{index: "scanProbe", typ: "int64", bean: "Probes", want: "ListByScanProbes(ctx context.Context, scanProbess []int64)"},
		{index: "uid,scanProbe", typ: "int64", unique: true, bean: "Probes", want: "ListByUidScanProbes(ctx context.Context, uid int64, scanProbess []int64)"},
		{index: "scanProbess,scanProbe", typ: "int64", bean: "Probes", want: "ListByScanProbessScanProbes(ctx context.Context, scanProbess int64, scanProbesss []int64)"},
		{index: "selectColumnsProbe", typ: "string", unique: true, bean: "Probes", want: "ListBySelectColumnsProbes(ctx context.Context, selectColumnsProbess []string)"},
		{index: "selectColumnsProbess,selectColumnsProbe", typ: "int64", bean: "Probes", want: "ListBySelectColumnsProbessSelectColumnsProbes(ctx context.Context, selectColumnsProbess int64, selectColumnsProbesss []int64)"},
		{index: "xs,dirtyProbesX", typ: "int64", bean: "Probes", want: "ListByXsDirtyProbesXs(ctx context.Context, xs int64, dirtyProbesXss []int64)"},
		{index: "len,nil,x", typ: "int64", want: "ListByLenNilXs(ctx context.Context, lens int64, nils int64, xs []int64)"},
		{index: "scanProbe", typ: "int64", bean: "Claims", want: "ListByScanProbes(ctx context.Context, scanProbes []int64)"}, // 不重名时不变
	} {
		t.Run(tc.bean+" "+tc.index+" "+tc.typ, func(t *testing.T) {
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
			schema := withBean(probeSchema(vars, readxml.Index{Variable: tc.index, Unique: tc.unique, Batch: true}), cmp.Or(tc.bean, "Probe"))
			mustContain(t, generate(t, schema), tc.want)
			if out, err := buildGenerated(t, schema); err != nil {
				t.Errorf("编不过: %v\n%s", err, out)
			}
		})
	}
}

// TestQueryParamsCompile 普通查询、Select 链、分区表的查询，列名本身就是函数体里用的名字时也编得过。
func TestQueryParamsCompile(t *testing.T) {
	for _, name := range []string{"scanProbe", "selectColumnsProbe", "selectTableProbe", "dirtyProbeX", "len", "nil"} {
		schema := probeSchema([]readxml.Variable{{Name: name, Type: "int64"}, {Name: "x", Type: "int32"}}, readxml.Index{Variable: name + ",x"}, readxml.Index{Variable: name})
		if out, err := buildGenerated(t, schema); err != nil {
			t.Errorf("列 %s 编不过: %v\n%s", name, err, out)
		}
	}
	src := partitionXML(`
    <variable name="createdAtTo" type="int64"/>
    <variable name="scanMsg" type="int64"/>`, `
    <index variable="createdAtTo,scanMsg"/>`)
	schema := parseSchema(t, src)
	mustContain(t, generate(t, schema), "ListByCreatedAtToScanMsg(ctx context.Context, createdAtTo int64, scanMsgs int64, createdAtFrom, createdAtTos int64)")
	if out, err := buildGenerated(t, schema); err != nil {
		t.Errorf("分区表编不过: %v\n%s", err, out)
	}
}

// TestListByPKCompiles 按主键查、删的参数名同样不盖住函数体里用的名字。
func TestListByPKCompiles(t *testing.T) {
	for _, pk := range []string{"scanProbe", "selectColumnsProbe", "nil", "true", "false"} {
		schema := withBean(probeSchema([]readxml.Variable{{Name: "uid", Type: "int64"}}), "Probes")
		schema.Beans[0].Variables[0].Name, schema.Tables[0].PrimaryKey.Variable = pk, pk
		if out, err := buildGenerated(t, schema); err != nil {
			t.Errorf("主键 %s 编不过: %v\n%s", pk, err, out)
		}
	}
}

// TestBeanNames bean 的名字在 Go 里、在生成的代码里有特殊含义时报错，说清是哪个 bean；只是相近的照常生成，编得过。
func TestBeanNames(t *testing.T) {
	const special, twice = "which already has a meaning", "is declared twice"
	for bean, want := range map[string]string{
		"Init": special, "init": special, "_init": special, "Context": special, "String": special, "Error": special, "Time": special,
		"Dbctx": special, "Func": special, "New": special, "Nil": special, "Iota": special,
		"DBName": twice, "dBName": twice, "d_BName": twice, "ReceiptTable": twice,
		"Inits": "", "InitX": "", "in_it": "", "dbName": "", "DBNames": "", "Main": "", "Contexts": "", "Errors": "", "Receipt": "", "T": "", "Ctx": "",
	} {
		s := probeSchema([]readxml.Variable{{Name: "uid", Type: "int64"}, {Name: "init", Type: "int32"}, {Name: "dBName", Type: "int32"}},
			readxml.Index{Variable: "uid,init", Batch: true})
		s.Beans[0].Name, s.Tables[0].Bean, s.Tables[0].Name = bean, bean, "receipt"
		files, err := generateAll(s)
		switch {
		case want != "":
			if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), fmt.Sprintf("bean %q", bean)) && !strings.Contains(err.Error(), fmt.Sprintf("bean name %q", bean)) {
				t.Errorf("bean %s: 期望 %q，实际 %v", bean, want, err)
			}
		case err != nil:
			t.Errorf("bean %s 是合法的: %v", bean, err)
		default:
			if err := typeCheck(files); err != nil {
				t.Errorf("bean %s: 生成的代码编不过: %v", bean, err)
			}
		}
	}
}

// TestPackageName 包名写错时说清楚，不生成编不过、没法导入的包。
func TestPackageName(t *testing.T) {
	for pkg, ok := range map[string]bool{"ptable": true, "string": true, "_": false, "type": false, "a-b": false, "main": false, "init": false} {
		s := probeSchema([]readxml.Variable{{Name: "uid", Type: "int64"}})
		s.Package = pkg
		files, err := generateAll(s)
		if !ok && (err == nil || !strings.Contains(err.Error(), fmt.Sprintf("package name %q", pkg))) || ok && (err != nil || typeCheck(files) != nil) {
			t.Errorf("package %s: %v", pkg, err)
		}
	}
}
