package ptable

import (
	"os/exec"
	"strings"
	"testing"
)

// TestSelectMisuseDoesNotCompile Select 链写错的用法编译期就报错：编译 testdata/selectmisuse（故意写错的包），
// 核对每一行都报了预期的编译错误、没有别的错误。运行时才查得出来的（运算符、同一边给两次）在 dbctx 的测试里。
func TestSelectMisuseDoesNotCompile(t *testing.T) {
	if testing.Short() {
		t.Skip("要调 go build")
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skipf("找不到 go: %v", err)
	}
	out, err := exec.Command(goBin, "build", "-gcflags=-e", "./testdata/selectmisuse").CombinedOutput()
	if err == nil {
		t.Fatal("testdata/selectmisuse 应该编不过")
	}

	want := map[string]string{
		"12": "SelectByUid(ctx, uid).WhereState undefined",             // state 不在索引里
		"13": `WhereConfId(">", 2).OrderById undefined`,                // 范围在 conf_id 上只能按 conf_id 排
		"14": "cannot use big (variable of type int64) as int32 value", // 值的类型是列的类型
		"15": "Limit(3).First undefined",                               // Limit 之后只有 List
		"16": "Desc().Desc undefined",                                  // Desc 一次
		"17": `WhereId(">", 1).List undefined`,                         // 没写 OrderBy
		"18": `AndId("<", 9).AndId undefined`,                          // 最多两个条件
		"19": "Select(ctx).WhereConfId undefined",                      // conf_id 前面要先定 uid
		"20": "SelectByUidActId undefined",                             // 唯一索引的等值查询用 GetByUidActId
		"21": `WhereConfId(">", 2).AndId undefined`,                    // And 只能在同一列
	}
	got := map[string]string{}
	for line := range strings.Lines(string(out)) {
		_, rest, ok := strings.Cut(line, "misuse.go:")
		if !ok {
			continue
		}
		n, msg, _ := strings.Cut(rest, ":")
		got[n] = msg
	}
	for n, w := range want {
		if !strings.Contains(got[n], w) {
			t.Errorf("第 %s 行应该报 %q，实际 %q", n, w, got[n])
		}
	}
	for n, msg := range got {
		if _, ok := want[n]; !ok {
			t.Errorf("第 %s 行有意料之外的错误: %s", n, msg)
		}
	}
	if t.Failed() {
		t.Logf("go build 的输出:\n%s", out)
	}
}
