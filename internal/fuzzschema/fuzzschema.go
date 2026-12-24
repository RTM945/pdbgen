// Package fuzzschema 给生成器的 fuzz 测试造 pdb.xml 的定义：把输入的字节当成一串选择，拼出一份 schema。
// 名字专挑容易出问题的：和生成代码自己的名字、Go 的关键字和内置名字、别的列只差一个 s 的。只有测试用它。
package fuzzschema

import (
	"slices"
	"strings"
	"time"

	"pdbgen/readxml"
)

var (
	beans  = []string{"Claims", "Mail", "MailBox", "user", "T", "claim", "Select", "DBName", "Init"}
	tables = []string{"claims", "user_mail", "user__mail", "mail_box", "user", "x_test", "select"}
	types  = []string{"int64", "int32", "string", "bool", "int16", "float64", "int8", "float32", "vector(3)"}

	// 里面的 T 换成 bean 名
	columns = []string{
		"uid", "confId", "state", "tag", "tags", "createdAt", "name", "value",
		"scanT", "selectColumnsT", "selectTableT", "selectAllT", "insertT", "insertArgsT", "updateColumnsT", "dirtyTUid", "dirtyTState", "newT",
		"len", "nil", "string", "int64", "any", "error", "make", "true",
		"s", "v", "op", "ok", "tx", "ids", "objs", "rows", "seen", "args", "from", "to", "time", "context",
		"setUid", "uidFrom", "createdAtFrom", "createdAtTo", "createdAtBetween", "user", "order", "x1", "init", "dBName",
	}

	// 应该报错的，偶尔用一次
	badColumns = []string{"type", "func", "ctx", "t", "o", "q", "query", "dbctx", "self", "loaded", "dirty", "tableName", "delete", "Bad", "not-go", ""}
	badTypes   = []string{"uint8", "vector(0)", ""}
	badBeans   = []string{"Type", "String", "Context", "init", "d_BName", "a-b", ""}
	badTables  = []string{"pdb", "Mail", "a-b", ""}
)

type choices []byte

// pick 用掉一个字节，选 0 到 n-1；字节用完了一直选 0。
func (c *choices) pick(n int) int {
	if len(*c) == 0 {
		return 0
	}
	b := (*c)[0]
	*c = (*c)[1:]
	return int(b) % n
}

func (c *choices) oneIn(n int) bool { return c.pick(n) == n-1 }

// from 从 good 里选一个，偶尔从 bad 里选。
func (c *choices) from(good, bad []string) string {
	if c.oneIn(60) {
		return bad[c.pick(len(bad))]
	}
	return good[c.pick(len(good))]
}

// New 用 data 拼一份 schema，同样的 data 总是得到同样的 schema。多数是合法的，也有不合法的。
func New(data []byte) *readxml.Schema {
	c := choices(data)
	s := &readxml.Schema{Package: "ptable", Schema: "public"}
	for range 1 + c.pick(3) {
		bean := readxml.Bean{Name: c.from(beans, badBeans)}
		name := c.from(tables, badTables)
		if slices.ContainsFunc(s.Tables, func(t readxml.Table) bool { return t.Name == name || t.Bean == bean.Name }) && !c.oneIn(20) {
			continue // 大多数时候不重名
		}
		s.Tables = append(s.Tables, table(&c, &bean, name))
		s.Beans = append(s.Beans, bean)
	}
	return s
}

func table(c *choices, bean *readxml.Bean, name string) readxml.Table {
	t := readxml.Table{Name: name, Bean: bean.Name, Lock: readxml.NoLock}
	column := func() string {
		name := strings.ReplaceAll(c.from(columns, badColumns), "T", readxml.PascalCase(bean.Name))
		switch c.pick(4) {
		case 2:
			return strings.TrimSuffix(name, "s")
		case 3:
			return name + "s"
		}
		return name
	}
	seen := map[string]bool{}
	var names []string
	add := func(name, typ string) {
		if seen[name] && !c.oneIn(20) {
			return
		}
		seen[name] = true
		names = append(names, name)
		bean.Variables = append(bean.Variables, readxml.Variable{Name: name, Type: typ})
	}

	pk := "id"
	if c.oneIn(4) {
		pk = column()
	}
	add(pk, "int64")
	partitioned := c.oneIn(4)
	t.PrimaryKey = &readxml.PrimaryKey{Variable: pk, AutoIncrement: true, Start: int64(c.pick(3)), Step: int64(c.pick(3))}
	for range 1 + c.pick(6) {
		typ := types[0]
		if c.oneIn(2) {
			typ = c.from(types, badTypes)
		}
		if partitioned && strings.HasPrefix(typ, "vector") {
			typ = "string"
		}
		add(column(), typ)
	}
	if partitioned {
		add("createdAt", "int64")
		t.PrimaryKey = &readxml.PrimaryKey{Variable: pk + ",createdAt"}
		t.Partition = &readxml.Partition{Variable: "createdAt", Interval: time.Duration(1+c.pick(40)) * 24 * time.Hour}
	}
	if !partitioned && c.oneIn(4) {
		t.Lock = names[c.pick(len(names))]
	}
	for range c.pick(4) {
		var vars []string
		for range 1 + c.pick(3) {
			if name := names[c.pick(len(names))]; !slices.Contains(vars, name) || c.oneIn(20) {
				vars = append(vars, name)
			}
		}
		ix := readxml.Index{Variable: strings.Join(vars, ",")}
		switch c.pick(6) {
		case 1, 2:
			ix.Batch = !partitioned || c.oneIn(20)
		case 3:
			ix.Unique = !partitioned || slices.Contains(vars, "createdAt")
		case 4:
			v := bean.Variables[c.pick(len(bean.Variables))]
			ix.Where, ix.Method = v.Name+"="+map[bool]string{true: "true", false: "-1"}[v.Type == "bool"], []string{"Open", "ByUid", "All"}[c.pick(3)]
		}
		t.Indexes = append(t.Indexes, ix)
	}
	return t
}
