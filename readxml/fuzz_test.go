package readxml

import (
	"bytes"
	"os"
	"reflect"
	"testing"
)

// FuzzParseSchema 任意输入要么报错，要么读成一份能检查的定义：不 panic，两次读出来的一样。
//
//	go test ./readxml -run '^$' -fuzz '^FuzzParseSchema$' -fuzztime 60s -fuzzminimizetime 20x
func FuzzParseSchema(f *testing.F) {
	for _, file := range []string{"../internal/example/pdb.xml", "../dbpool/testdata/partition/pdb.xml", "../dbpool/testdata/vector/pdb.xml"} {
		data, err := os.ReadFile(file)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(data)
	}
	f.Add([]byte(`<pdb><bean name="A"><variable name="id" type="int64"/><variable name="f" type="bool"/></bean><table name="a" bean="A" lock="none"><primaryKey variable="id" autoIncrement="1" start="-1"/><index where="f=true" method="F" name="x"/></table></pdb>`))
	f.Fuzz(func(t *testing.T, data []byte) {
		s1, err1 := ParseSchema(bytes.NewReader(data), "pdb.xml")
		s2, err2 := ParseSchema(bytes.NewReader(data), "pdb.xml")
		if (err1 == nil) != (err2 == nil) || err1 != nil && err1.Error() != err2.Error() || !reflect.DeepEqual(s1, s2) {
			t.Fatalf("两次读出来的不一样: %v / %v", err1, err2)
		}
		if err1 != nil {
			return
		}
		if p1, p2 := Check(s1), Check(s2); !reflect.DeepEqual(p1, p2) {
			t.Fatalf("两次检查的结果不一样: %v / %v", p1, p2)
		}
	})
}
