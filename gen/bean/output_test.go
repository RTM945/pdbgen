package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pdbgen/readxml"
)

func parseSchema(t *testing.T, src string) *readxml.Schema {
	t.Helper()
	s, err := readxml.ParseSchema(strings.NewReader(src), "pdb.xml")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestPtableIsUpToDate 仓库里的 ptable 是由 pdb.xml 生成的最新结果，也没有残留的旧生成文件。
// 改了 pdb.xml、模板或者生成器，都要重新生成：go run ./gen/bean -schema ./internal/example/pdb.xml
func TestPtableIsUpToDate(t *testing.T) {
	for _, schemaFile := range []string{"../../internal/example/pdb.xml", "../../internal/example/purchase/pdb.xml", "../../dbpool/testdata/partition/pdb.xml", "../../dbpool/testdata/vector/pdb.xml"} {
		t.Run(schemaFile, func(t *testing.T) { checkUpToDate(t, schemaFile) })
	}
}

func checkUpToDate(t *testing.T, schemaFile string) {
	schema, err := readxml.LoadSchema(schemaFile)
	if err != nil {
		t.Fatal(err)
	}
	files, err := generateAll(schema)
	if err != nil {
		t.Fatal(err)
	}
	dir := outputDir(schemaFile, schema.GenOutput)
	for name, want := range files {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s 不是最新的（err=%v），重新生成：go run ./gen/bean -schema %s", name, err, strings.TrimPrefix(schemaFile, "../../"))
		}
	}
	stale, err := staleFiles(dir, files)
	if err != nil {
		t.Fatal(err)
	}
	if len(stale) > 0 {
		t.Errorf("ptable 里有不再需要的生成文件 %v，重新生成会删掉它们", stale)
	}
}

// TestGenerateAllReportsLines 所有表的问题一次报出来，每条都带 pdb.xml 的行号。
func TestGenerateAllReportsLines(t *testing.T) {
	_, err := generateAll(parseSchema(t, `<pdb>
  <bean name="A">
    <variable name="id" type="int64"/>
    <variable name="type" type="int32"/>
  </bean>
  <table name="a" bean="A">
    <primaryKey variable="id" autoIncrement="true"/>
    <index variable="missing"/>
  </table>
  <table name="Bad" bean="A">
    <primaryKey variable="id" autoIncrement="true"/>
  </table>
  <table name="item" bean="Nope"/>
</pdb>`))
	if err == nil {
		t.Fatal("应该报错")
	}
	for _, want := range []string{
		`pdb.xml:10: table "Bad": the table name may only use lowercase letters`,
		`pdb.xml:4: table "a": column name "type" is a Go keyword`,
		`pdb.xml:8: table "a": index (missing): column "missing" is not in the bean`,
		`pdb.xml:13: table "item": bean "Nope" is not defined`,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("错误里应该有 %q，实际:\n%v", want, err)
		}
	}
}

// TestFileNameIsNotTest _test 结尾的表名不能生成测试文件，否则整张表从构建里消失。
func TestFileNameIsNotTest(t *testing.T) {
	if strings.HasSuffix(fileName("ab_test"), "_test.go") {
		t.Fatal("_test 结尾的表名不能生成测试文件")
	}
}

// TestWriteFiles 内容没变的不重写；不再需要的生成文件删掉（包括以前的 <表名>.go），手写的文件不碰。
func TestWriteFiles(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gen := header + "\n\npackage ptable\n"
	write("user.go", gen)                       // 旧的文件名
	write("dropped.pdb.go", gen)                // 表已经从 pdb.xml 里删了
	write("helper.go", "package ptable\n")      // 手写的
	write("helper_test.go", "package ptable\n") // 手写的测试
	write("kept.pdb.go", gen+"// same\n")       // 内容没变
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "kept.pdb.go"), old, old); err != nil {
		t.Fatal(err)
	}

	var log bytes.Buffer
	files := map[string][]byte{"user.pdb.go": []byte(gen), "kept.pdb.go": []byte(gen + "// same\n")}
	if err := writeFiles(dir, files, &log); err != nil {
		t.Fatal(err)
	}

	for name, exists := range map[string]bool{
		"user.pdb.go": true, "kept.pdb.go": true, "helper.go": true, "helper_test.go": true,
		"user.go": false, "dropped.pdb.go": false,
	} {
		_, err := os.Stat(filepath.Join(dir, name))
		if exists != (err == nil) {
			t.Errorf("%s: 期望存在=%v，实际 err=%v", name, exists, err)
		}
	}
	if fi, err := os.Stat(filepath.Join(dir, "kept.pdb.go")); err != nil || !fi.ModTime().Equal(old) {
		t.Errorf("内容没变的文件不应该重写")
	}
	if got := log.String(); strings.Contains(got, "kept.pdb.go") || !strings.Contains(got, "removed") {
		t.Errorf("日志不对:\n%s", got)
	}
}

func TestOutputDir(t *testing.T) {
	if got, want := outputDir(filepath.Join("app", "test", "pdb.xml"), "./ptable"), filepath.Join("app", "test", "ptable"); got != want {
		t.Errorf("相对路径应该相对 pdb.xml 所在的目录：期望 %s，实际 %s", want, got)
	}
	abs, _ := filepath.Abs("out")
	if got := outputDir("pdb.xml", abs); got != abs {
		t.Errorf("绝对路径原样用：期望 %s，实际 %s", abs, got)
	}
}

// TestGeneratedImportsOwnModule 生成代码导入的 dbctx 和生成器在同一个模块里。
func TestGeneratedImportsOwnModule(t *testing.T) {
	if dbctxImport != "pdbgen/dbctx" {
		t.Fatalf("dbctx 的导入路径应该是 pdbgen/dbctx，实际 %s", dbctxImport)
	}
	src := generate(t, probeSchema([]readxml.Variable{{Name: "name", Type: "string"}}))
	mustContain(t, src, header+"\n", `"pdbgen/dbctx"`, `FROM \"public\".\"probe\"`)
}

// TestRunWritesNextToSchema genOutput 相对 pdb.xml 所在的目录：从别的目录运行，生成的文件也在 pdb.xml 旁边；
// 再跑一次，内容没变，什么都不写。
func TestRunWritesNextToSchema(t *testing.T) {
	dir := t.TempDir()
	schemaFile := filepath.Join(dir, "pdb.xml")
	if err := os.WriteFile(schemaFile, []byte(`<pdb genOutput="./out">
  <bean name="Probe"><variable name="id" type="int64"/><variable name="uid" type="int64"/></bean>
  <table name="probe" bean="Probe" lock="none"><primaryKey variable="id" autoIncrement="true"/></table>
</pdb>`), 0o644); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	if err := run(schemaFile, &log); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "out", "probe.pdb.go")); err != nil {
		t.Fatalf("应该生成在 pdb.xml 旁边的 out 目录里: %v（日志：%s）", err, log.String())
	}
	log.Reset()
	if err := run(schemaFile, &log); err != nil {
		t.Fatal(err)
	}
	if log.Len() != 0 {
		t.Fatalf("内容没变，第二次不应该写任何文件，实际:\n%s", log.String())
	}
}

// TestVectorColumnErrors 向量列写错的地方都报出来。
func TestVectorColumnErrors(t *testing.T) {
	_, err := generateAll(parseSchema(t, `<pdb>
  <bean name="A">
    <variable name="id" type="int64"/>
    <variable name="e" type="vector(3)"/>
    <variable name="f" type="vector(0)"/>
  </bean>
  <table name="a" bean="A">
    <primaryKey variable="id" autoIncrement="true"/>
    <index variable="e"/>
  </table>
  <bean name="B">
    <variable name="uid" type="int64"/>
    <variable name="createdAt" type="int64"/>
    <variable name="e" type="vector(3)"/>
  </bean>
  <table name="b" bean="B">
    <primaryKey variable="uid,createdAt"/>
    <partition variable="createdAt" interval="720h"/>
  </table>
</pdb>`))
	if err == nil {
		t.Fatal("应该报错")
	}
	for _, want := range []string{
		`pdb.xml:5: table "a": column "f" has unsupported type "vector(0)"`,
		`pdb.xml:9: table "a": index (e): vector column "e" cannot be in an index`,
		`pdb.xml:14: table "b": column "e": vector columns are not supported in partitioned tables`,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("错误里应该有 %q，实际:\n%v", want, err)
		}
	}
}

// TestGeneratorRejectsNonGeneratedFile 要写的文件名被手写文件占着时报错，一个文件都不写。
func TestGeneratorRejectsNonGeneratedFile(t *testing.T) {
	dir := t.TempDir()
	const handWritten = "package ptable\n\n// 手写的\n"
	if err := os.WriteFile(filepath.Join(dir, "probe.pdb.go"), []byte(handWritten), 0o644); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{"a.pdb.go": []byte(header + "\n"), "probe.pdb.go": []byte(header + "\n")}
	err := writeFiles(dir, files, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "probe.pdb.go was not generated by genbean") {
		t.Errorf("应该拒绝覆盖手写文件，实际 err=%v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "probe.pdb.go")); string(got) != handWritten {
		t.Errorf("手写文件被改了:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "a.pdb.go")); err == nil {
		t.Error("报错时不应该写别的文件")
	}
}
