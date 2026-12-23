package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"

	"pdbgen/internal/fuzzschema"
	"pdbgen/readxml"
)

// 生成器的承诺：一份 schema 要么报错，要么生成编得过的代码。

// deps 导入 dbctx 和它依赖的包：编译好的类型信息在哪个文件里由 go list 给出，只读一次。
var deps = sync.OnceValues(func() (types.Importer, error) {
	out, err := exec.Command("go", "list", "-export", "-deps", "-f", "{{.ImportPath}}={{.Export}}", dbctxImport).Output()
	files := map[string]string{}
	for line := range strings.Lines(string(out)) {
		path, file, _ := strings.Cut(strings.TrimSpace(line), "=")
		files[path] = file
	}
	return importer.ForCompiler(token.NewFileSet(), "gc", func(path string) (io.ReadCloser, error) { return os.Open(files[path]) }), err
})

// typeCheck 检查生成的几个文件合成一个包编不编得过。用 go/types，不启动 go build，一秒能查几千份。
func typeCheck(files map[string][]byte) error {
	imports, err := deps()
	if err != nil {
		return err
	}
	fset := token.NewFileSet()
	var parsed []*ast.File
	for _, name := range slices.Sorted(maps.Keys(files)) {
		f, err := parser.ParseFile(fset, name, files[name], parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		parsed = append(parsed, f)
	}
	_, err = (&types.Config{Importer: imports}).Check("ptable", fset, parsed, nil)
	return err
}

// checkGenerate 检查一份 schema：报错，或者生成的代码编得过、再生成一次一模一样。返回是不是生成了。
func checkGenerate(t *testing.T, schema *readxml.Schema) bool {
	t.Helper()
	files, err := generateAll(schema)
	if err != nil {
		return false
	}
	if err := typeCheck(files); err != nil {
		t.Errorf("生成的代码编不过: %v\n%s", err, describe(schema))
	}
	if again, err := generateAll(schema); err != nil || !maps.EqualFunc(files, again, bytes.Equal) {
		t.Errorf("两次生成的不一样: %v\n%s", err, describe(schema))
	}
	return true
}

func describe(schema *readxml.Schema) string {
	var b strings.Builder
	for i, table := range schema.Tables {
		fmt.Fprintf(&b, "table %s bean %s lock=%s pk=%+v partition=%+v\n", table.Name, table.Bean, table.Lock, *table.PrimaryKey, table.Partition)
		for _, v := range schema.Beans[i].Variables {
			fmt.Fprintf(&b, "\t%s %s\n", v.Name, v.Type)
		}
		for _, index := range table.Indexes {
			fmt.Fprintf(&b, "\tindex %+v\n", index)
		}
	}
	return b.String()
}

func randomBytes(r *rand.Rand) []byte {
	data := make([]byte, r.IntN(120))
	for i := range data {
		data[i] = byte(r.Uint32())
	}
	return data
}

// TestGenerateRandom 用固定的种子跑几百份 schema，go test 每次都跑。跑得更久用 FuzzGenerate。
func TestGenerateRandom(t *testing.T) {
	const n = 400
	generated := 0
	for seed := range uint64(n) {
		if checkGenerate(t, fuzzschema.New(randomBytes(rand.New(rand.NewPCG(seed, 0))))) {
			generated++
		}
	}
	t.Logf("%d 份里 %d 份生成了代码，其余报错", n, generated)
	if generated < n/5 {
		t.Errorf("只有 %d 份生成了代码，太少，测不到东西", generated)
	}
}

// FuzzGenerate 一直跑下去找反例，失败的输入存在 testdata/fuzz 里，之后 go test 会一直带着它跑。
// 不写 -fuzzminimizetime 时，go 会把大半时间花在压缩样本上：
//
//	go test ./gen/bean -run '^$' -fuzz '^FuzzGenerate$' -fuzztime 60s -fuzzminimizetime 20x
func FuzzGenerate(f *testing.F) {
	for seed := range uint64(20) {
		f.Add(randomBytes(rand.New(rand.NewPCG(seed, 1))))
	}
	f.Fuzz(func(t *testing.T, data []byte) { checkGenerate(t, fuzzschema.New(data)) })
}
