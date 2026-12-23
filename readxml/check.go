package readxml

import (
	"fmt"
	"go/token"
	"slices"
	"strings"
)

// Problem 是 schema 里的一个问题。
type Problem struct {
	Table   int // schema.Tables 的下标，-1 表示不属于某一张表
	Line    int // pdb.xml 的行号
	Message string
}

// maxIdentifier 是 PostgreSQL 标识符的最大字节数（NAMEDATALEN - 1）。更长的名字建对象时会被截断（只给一个 NOTICE），
// 之后按全名就找不到它了：每次都会重新生成 CREATE INDEX，也永远不会检查它的定义。
const maxIdentifier = 63

// Check 检查两个生成器都依赖的语义：表、列、主键、索引、分区的定义和名字，所有问题一次返回。
// genddl 接受的 schema 和 genbean 接受的只差 genbean 自己的规则：Go 关键字、保留名、列数上限、lock、生成的方法名重复。
func Check(schema *Schema) []Problem {
	c := &checker{schema: schema, names: map[string]owner{}}
	if n := len(schema.Schema); n > maxIdentifier {
		c.problems = append(c.problems, Problem{-1, 1, fmt.Sprintf("schema %q is %d bytes long, over the PostgreSQL limit of %d", schema.Schema, n, maxIdentifier)})
	}
	tables := map[string]int{}
	for i, t := range schema.Tables {
		c.index, c.table = i, t
		before := len(c.problems)
		if !validTableName(t.Name) {
			c.add(t.Line, "the table name may only use lowercase letters, digits and underscores, and must start with a letter")
		} else if line, ok := tables[t.Name]; ok {
			c.add(t.Line, "already defined on line %d", line)
		} else {
			tables[t.Name] = t.Line
			c.checkTable()
		}
		if len(c.problems) == before { // 有别的问题时，名字的问题多半是它带出来的
			c.checkNames()
		}
	}
	return c.problems
}

type owner struct {
	what string
	line int
}

type checker struct {
	schema   *Schema
	index    int
	table    Table
	names    map[string]owner // 表、主键、索引在 PostgreSQL 里共用一个命名空间
	problems []Problem
}

func (c *checker) add(line int, format string, args ...any) {
	c.problems = append(c.problems, Problem{c.index, line, fmt.Sprintf("table %q: ", c.table.Name) + fmt.Sprintf(format, args...)})
}

// validTableName 报告表名是不是小写字母开头的 snake_case：它同时是 SQL 表名、Go 文件名和 Go 名字的一部分，
// 只用小写字母、数字和下划线，大小写不敏感的文件系统上也不会两张表写进同一个文件。
func validTableName(name string) bool {
	for i, c := range name {
		switch {
		case c >= 'a' && c <= 'z':
		case i > 0 && (c >= '0' && c <= '9' || c == '_'):
		default:
			return false
		}
	}
	return name != ""
}

// scalarTypes 是列能用的 Go 类型，除此之外还有 vector(N)。
var scalarTypes = []string{"int64", "int32", "int16", "int8", "string", "bool", "float32", "float64"}

func (c *checker) checkTable() {
	t := c.table
	bean, err := FindBean(c.schema, t.Bean)
	if err != nil {
		c.add(t.Line, "bean %q is not defined", t.Bean)
		return
	}
	types := make(map[string]string, len(bean.Variables))
	columns := make(map[string]string, len(bean.Variables))
	for _, v := range bean.Variables {
		_, vector := VectorDims(v.Type)
		column := SnakeCase(v.Name)
		switch {
		case !token.IsIdentifier(v.Name) && !token.IsKeyword(v.Name) || v.Name[0] < 'a' || v.Name[0] > 'z':
			c.add(v.Line, "column name %q must be a Go identifier that starts with a lowercase letter", v.Name)
		case !vector && !slices.Contains(scalarTypes, v.Type):
			c.add(v.Line, "column %q has unsupported type %q (supported: %s, vector(N) with N from 1 to 16000)", v.Name, v.Type, strings.Join(scalarTypes, ", "))
		case vector && t.Partition != nil:
			c.add(v.Line, "column %q: vector columns are not supported in partitioned tables", v.Name)
		}
		if _, ok := types[v.Name]; ok {
			c.add(v.Line, "duplicate column %q", v.Name)
		} else if other, ok := columns[column]; ok {
			c.add(v.Line, "columns %q and %q have the same name %q in the database", other, v.Name, column)
		}
		types[v.Name], columns[column] = v.Type, v.Name
	}

	pk := t.PrimaryKey
	if pk == nil {
		c.add(t.Line, "missing <primaryKey>")
		return
	}
	if t.Partition != nil {
		for _, p := range CheckPartition(bean, t) {
			c.add(p.Line, "%s", p.Message)
		}
	} else {
		// 身份表、Insert 回填、GetById 的缓存都按 int64 自增主键实现，其他主键一律拒绝
		switch typ, ok := types[pk.Variable]; {
		case !ok:
			c.add(pk.Line, "primary key %q is not in the bean", pk.Variable)
		case typ != "int64" || !pk.AutoIncrement:
			c.add(pk.Line, "primary key %q must be int64 with autoIncrement=\"true\"", pk.Variable)
		case pk.Start < 0 || pk.Step < 0:
			c.add(pk.Line, "primary key start and step must be >= 0")
		}
	}

	seen := map[string]bool{strings.Join(pk.Variables(), ","): true}
	for _, index := range t.Indexes {
		c.checkIndex(bean, types, seen, index)
	}
}

func (c *checker) checkIndex(bean *Bean, types map[string]string, seen map[string]bool, index Index) {
	vars := SplitTrimSpace(index.Variable)
	key := strings.Join(vars, ",")
	switch {
	case index.Where != "":
		conds, err := ParseWhere(bean, c.table.PrimaryKey.Variable, index.Where)
		switch {
		case err != nil:
			c.add(index.Line, "%v", err)
			return
		case !token.IsIdentifier(index.Method) || !token.IsExported(index.Method):
			c.add(index.Line, "partial index (where=%q) needs a method name: a Go identifier that starts with an uppercase letter", index.Where)
			return
		case len(vars) == 0 && index.Unique:
			c.add(index.Line, "partial index %s has no variable, so it cannot be unique", index.Method)
			return
		}
		key += " WHERE " + WhereSQL(conds, func(s string) string { return s })
	case index.Method != "":
		c.add(index.Line, "method=%q is only for partial indexes; add where", index.Method)
		return
	case len(vars) == 0:
		c.add(index.Line, "<index> needs variable or where")
		return
	}
	if seen[key] {
		c.add(index.Line, "index (%s) repeats the primary key or another index", key)
		return
	}
	seen[key] = true
	for i, name := range vars {
		typ, ok := types[name]
		_, vector := VectorDims(typ)
		switch {
		case !ok:
			c.add(index.Line, "index (%s): column %q is not in the bean", key, name)
		case slices.Contains(vars[:i], name):
			c.add(index.Line, "index (%s): duplicate column %q", key, name)
		case vector:
			c.add(index.Line, "index (%s): vector column %q cannot be in an index", key, name)
		}
	}
}

// checkNames 检查数据库里的名字：都不超过 63 字节；表、主键、索引的名字在 schema 里不重复。
func (c *checker) checkNames() {
	t := c.table
	tooLong := func(line int, what, name, hint string) {
		if len(name) > maxIdentifier {
			c.add(line, "%s %q is %d bytes long, over the PostgreSQL limit of %d%s", what, name, len(name), maxIdentifier, hint)
		}
	}
	unique := func(line int, what, name string) {
		if other, ok := c.names[name]; ok {
			c.add(line, "%s %q has the same name as the %s on line %d (tables, primary keys and indexes share names in a schema)", what, name, other.what, other.line)
			return
		}
		c.names[name] = owner{what, line}
	}
	tooLong(t.Line, "table name", t.Name, "")
	unique(t.Line, "table", t.Name)
	bean, _ := FindBean(c.schema, t.Bean)
	for _, v := range bean.Variables {
		tooLong(v.Line, "column name", SnakeCase(v.Name), "")
	}
	name := t.PrimaryKeyName()
	tooLong(t.PrimaryKey.Line, "primary key name", name, "; set a shorter one with <primaryKey name=\"...\">")
	unique(t.PrimaryKey.Line, "primary key", name)
	for _, index := range t.Indexes {
		name := t.IndexName(index)
		tooLong(index.Line, "index name", name, "; set a shorter one with <index name=\"...\">")
		unique(index.Line, "index", name)
	}
	if t.Partition != nil { // 分区由服务建（生成的 CreatePartitions），名字是 <表名>_YYYYMMDD
		tooLong(t.Line, "partition name", t.Name+"_00000000", "; use a shorter table name")
	}
}

// At 是错误信息开头的位置：pdb.xml:12: 。schema 不是从文件读的（测试里拼的）时为空。
func (s *Schema) At(line int) string {
	if s.File == "" {
		return ""
	}
	return fmt.Sprintf("%s:%d: ", s.File, line)
}

// PrimaryKeyName 是主键约束在数据库里的名字。
func (t Table) PrimaryKeyName() string {
	if t.PrimaryKey.Name != "" {
		return t.PrimaryKey.Name
	}
	return "pk_" + t.Name + "_" + strings.Join(snakeCases(t.PrimaryKey.Variables()), "_")
}

// IndexName 是索引在数据库里的名字。
func (t Table) IndexName(index Index) string {
	switch {
	case index.Name != "":
		return index.Name
	case index.Where != "":
		return "idx_" + t.Name + "_where_" + SnakeCase(index.Method)
	}
	return "idx_" + t.Name + "_" + strings.Join(snakeCases(SplitTrimSpace(index.Variable)), "_")
}

func snakeCases(names []string) []string {
	result := make([]string, len(names))
	for i, name := range names {
		result[i] = SnakeCase(name)
	}
	return result
}
