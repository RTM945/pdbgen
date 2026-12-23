// genddl 读 pdb.xml，连上 url 指的库读出真实的表结构，把要执行的 DDL 打到 stdout（不执行）：
//
//	go run pdbgen/gen/ddl -schema path/to/pdb.xml > ddl.sql
//	go run pdbgen/gen/ddl -schema path/to/pdb.xml -url "$DB_URL" > ddl.sql   # 连别的库（url 带密码，不写进 pdb.xml）
//	go run pdbgen/gen/ddl -schema new/pdb.xml -base old/pdb.xml > ddl.sql   # 不连库：从 old 建出来的库升到 new 的增量
//	go run pdbgen/gen/ddl -schema path/to/pdb.xml -base empty > ddl.sql      # 不连库：完整的建表语句
//
// 只做增量：缺的 schema、表、列、主键、索引才生成；已有的只校验，对不上就报错，不改类型、不 DROP、不重建。
// 输出包在一个事务里（PostgreSQL 的 DDL 是事务性的），执行到一半失败不会留下半套结构。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"pdbgen/readxml"
)

type DBTable struct {
	Name       string
	Columns    map[string]DBColumn
	Indexes    map[string]DBIndex
	PrimaryKey *DBPrimaryKey
	Partition  string // 分区表的分区键（pg_get_partkeydef）：RANGE (created_at)；普通表为空
}

type DBColumn struct {
	Name       string
	DataType   string
	IsNullable bool
	IsIdentity bool
	HasDefault bool
}

type DBPrimaryKey struct {
	Name    string
	Columns []string
}

type DBIndex struct {
	Name    string
	Unique  bool
	Columns []string
	Where   string // 部分索引的条件，pg_get_expr 反解出来的；普通索引为空
	Def     string // pg_get_indexdef 里 USING 后面的部分：btree (uid, conf_id)
	Invalid bool   // CREATE INDEX CONCURRENTLY 失败或者还没建完：查询用不上，唯一约束也不可靠
}

func main() {
	schemaFile := flag.String("schema", "./pdb.xml", "path of pdb.xml")
	url := flag.String("url", "", "database to connect to, instead of the url in pdb.xml (use it to keep a password out of pdb.xml); empty = the url in pdb.xml")
	base := flag.String("base", "", "do not connect; compare with the tables of another pdb.xml and print the changes between the two versions; "+
		"the word empty = an empty database (print the full DDL); not set = connect to the database")
	flag.Parse()

	if err := run(*schemaFile, *url, *base, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "genddl:", err)
		os.Exit(1)
	}
}

// baseEmpty 是 -base 的特殊值：当库是空的
const baseEmpty = "empty"

func run(schemaFile, url, base string, out io.Writer) error {
	schema, err := readxml.LoadSchema(schemaFile)
	if err != nil {
		return err
	}
	if base != "" {
		existing := map[string]*DBTable{}
		if base != baseEmpty {
			baseSchema, err := readxml.LoadSchema(base)
			if err != nil {
				return err
			}
			if existing, err = tablesFromSchema(baseSchema, schema.Schema); err != nil {
				return err
			}
		}
		ddl, err := generateFrom(schema, existing)
		if err != nil {
			return err
		}
		_, err = io.WriteString(out, ddl)
		return err
	}
	if url != "" {
		schema.URL = url
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	conn, err := connect(ctx, schema.URL)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())

	ddl, err := generate(ctx, schema, conn)
	if err != nil {
		return err
	}
	_, err = io.WriteString(out, ddl)
	return err
}

// connect 连库。和运行时一样用 QueryExecModeExec（不缓存 prepared statement），经过 pgBouncer 的事务池也能用。
func connect(ctx context.Context, url string) (*pgx.Conn, error) {
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	cfg.DefaultQueryExecMode = pgx.QueryExecModeExec
	return pgx.ConnectConfig(ctx, cfg)
}

// checkSchema 检查 schema 的定义（readxml.Check，和 genbean 用同一份规则），所有问题一次报出来。
func checkSchema(schema *readxml.Schema) error {
	var errs []string
	for _, p := range readxml.Check(schema) {
		errs = append(errs, schema.At(p.Line)+p.Message)
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "\n"))
	}
	return nil
}

// partitionKey 是分区表的分区键，和 pg_get_partkeydef 的写法一样；普通表为空。
func partitionKey(table readxml.Table) string {
	if table.Partition == nil {
		return ""
	}
	return "RANGE (" + quoteIdent(readxml.SnakeCase(table.Partition.Variable)) + ")"
}

// normalizePartitionKey 去掉引号再比：pg_get_partkeydef 只给需要引号的列名加引号。
func normalizePartitionKey(s string) string { return strings.ReplaceAll(s, `"`, "") }

// checkPartitionKey 核对库里的表是不是按 pdb.xml 写的那样分区。PostgreSQL 不能把已有的表改成（或改掉）分区表，
// 对不上只能人工重建、搬数据。
func checkPartitionKey(schema *readxml.Schema, table readxml.Table, dbTable *DBTable) error {
	want := partitionKey(table)
	if normalizePartitionKey(dbTable.Partition) == normalizePartitionKey(want) {
		return nil
	}
	show := func(s string) string {
		if s == "" {
			return "not partitioned"
		}
		return "PARTITION BY " + s
	}
	return fmt.Errorf("%stable %s partition mismatch: db=%s xml=%s (the partitioning of an existing table cannot be changed; create a new table and move the data)",
		schema.At(table.Line), table.Name, show(dbTable.Partition), show(want))
}

// snakeColumns 把变量名换成列名。
func snakeColumns(variables []string) []string {
	columns := make([]string, len(variables))
	for i, v := range variables {
		columns[i] = readxml.SnakeCase(v)
	}
	return columns
}

// generate 读出库里 schema 下现有的表结构，生成 DDL。
func generate(ctx context.Context, schema *readxml.Schema, conn *pgx.Conn) (string, error) {
	dbTables, err := inspectDatabase(ctx, conn, schema.Schema)
	if err != nil {
		return "", err
	}
	return generateFrom(schema, dbTables)
}

// tablesFromSchema 返回 base 这份 pdb.xml 用 genddl 建出来的库里 schemaName 下的表结构，和 inspectDatabase 读出来的一样
// （TestTablesFromSchemaMatchDatabase 核对）：-base 不连库时拿它当库里现有的。base 的 schema 不是 schemaName 时那里没有表。
func tablesFromSchema(base *readxml.Schema, schemaName string) (map[string]*DBTable, error) {
	if err := checkSchema(base); err != nil {
		return nil, err
	}
	result := make(map[string]*DBTable)
	if base.Schema != schemaName {
		return result, nil
	}
	for _, table := range base.Tables {
		bean, err := readxml.FindBean(base, table.Bean)
		if err != nil {
			return nil, fmt.Errorf("%stable %s: %w", base.At(table.Line), table.Name, err)
		}
		dbTable := &DBTable{
			Name:      table.Name,
			Columns:   make(map[string]DBColumn),
			Indexes:   make(map[string]DBIndex),
			Partition: partitionKey(table),
		}
		for _, v := range bean.Variables {
			columnType, defaultValue, err := sqlType(v.Type)
			if err != nil {
				return nil, fmt.Errorf("%stable %s column %s: %w", base.At(v.Line), table.Name, v.Name, err)
			}
			name := readxml.SnakeCase(v.Name)
			identity := table.PrimaryKey.AutoIncrement && v.Name == table.PrimaryKey.Variable
			dbTable.Columns[name] = DBColumn{
				Name:       name,
				DataType:   normalizeDBType(columnType),
				IsIdentity: identity,
				HasDefault: defaultValue != "" && !identity,
			}
		}
		if table.PrimaryKey != nil {
			name, columns := table.PrimaryKeyName(), snakeColumns(table.PrimaryKey.Variables())
			dbTable.PrimaryKey = &DBPrimaryKey{Name: name, Columns: columns}
			// 主键约束自带一个同名的唯一索引，inspectDatabase 读索引时也会读到它
			dbTable.Indexes[name] = DBIndex{Name: name, Unique: true, Columns: columns, Def: indexDef(columns)}
		}
		for _, index := range table.Indexes {
			columns, where, err := indexDefinition(base, table, index)
			if err != nil {
				return nil, err
			}
			name := table.IndexName(index)
			dbTable.Indexes[name] = DBIndex{Name: name, Unique: index.Unique, Columns: columns, Where: where, Def: indexDef(columns)}
		}
		result[table.Name] = dbTable
	}
	return result, nil
}

// generateFrom 按库里现有的表结构 dbTables 生成 DDL。输出包在 BEGIN / COMMIT 里：中途有一条失败，整个脚本都不生效。
func generateFrom(schema *readxml.Schema, dbTables map[string]*DBTable) (string, error) {
	if err := checkSchema(schema); err != nil {
		return "", err
	}

	var b strings.Builder

	b.WriteString("-- Generated by genddl from pdb.xml. Review before running.\n\nBEGIN;\n\n")

	// schema 不存在时创建
	fmt.Fprintf(
		&b,
		"CREATE SCHEMA IF NOT EXISTS %s;\n\n",
		quoteIdent(schema.Schema),
	)

	for _, table := range schema.Tables {
		_, exists := dbTables[table.Name]

		b.WriteString(
			fmt.Sprintf(
				"-- ============================================================\n"+
					"-- TABLE: %s.%s\n"+
					"-- ============================================================\n\n",
				schema.Schema,
				table.Name,
			),
		)

		if !exists {
			if err := generateMissingTableDDL(&b, schema, table); err != nil {
				return "", err
			}

			b.WriteString("\n")
			continue
		}

		if err := generateAlterDDL(&b, schema, table, dbTables); err != nil {
			return "", err
		}

		b.WriteString("\n\n")
	}
	b.WriteString("COMMIT;\n")

	return b.String(), nil
}

func inspectDatabase(ctx context.Context, conn *pgx.Conn, schemaName string) (map[string]*DBTable, error) {
	result := make(map[string]*DBTable)

	rows, err := conn.Query(
		ctx,
		`
SELECT t.table_name, COALESCE(pg_get_partkeydef(c.oid), '')
FROM information_schema.tables t
JOIN pg_namespace n
	ON n.nspname = t.table_schema
JOIN pg_class c
	ON c.relnamespace = n.oid
	AND c.relname = t.table_name
WHERE t.table_schema = $1
  AND t.table_type = 'BASE TABLE'
  AND NOT c.relispartition
ORDER BY t.table_name
`,
		schemaName,
	)
	if err != nil {
		return nil, err
	}

	for rows.Next() {
		var tableName, partition string

		if err := rows.Scan(&tableName, &partition); err != nil {
			rows.Close()
			return nil, err
		}

		result[tableName] = &DBTable{
			Name:      tableName,
			Columns:   make(map[string]DBColumn),
			Indexes:   make(map[string]DBIndex),
			Partition: partition,
		}
	}

	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}

	rows.Close()

	// columns
	rows, err = conn.Query(
		ctx,
		`
SELECT
	table_name,
	column_name,
	-- pgvector 的列 data_type 是 USER-DEFINED，维数在 atttypmod 里（没写维数是 -1）
	CASE WHEN udt_name = 'vector' THEN (
		SELECT 'vector(' || a.atttypmod || ')'
		FROM pg_attribute a
		WHERE a.attrelid = format('%I.%I', table_schema, table_name)::regclass
		  AND a.attname = column_name
	) ELSE data_type END,
	is_nullable,
	is_identity,
	column_default IS NOT NULL
FROM information_schema.columns
WHERE table_schema = $1
ORDER BY table_name, ordinal_position
`,
		schemaName,
	)
	if err != nil {
		return nil, err
	}

	for rows.Next() {
		var (
			tableName  string
			columnName string
			dataType   string
			nullable   string
			identity   string
			hasDefault bool
		)

		if err := rows.Scan(
			&tableName,
			&columnName,
			&dataType,
			&nullable,
			&identity,
			&hasDefault,
		); err != nil {
			rows.Close()
			return nil, err
		}

		table, ok := result[tableName]
		if !ok {
			continue
		}

		table.Columns[columnName] = DBColumn{
			Name:       columnName,
			DataType:   normalizeDBType(dataType),
			IsNullable: nullable == "YES",
			IsIdentity: identity == "YES",
			HasDefault: hasDefault,
		}
	}

	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}

	rows.Close()

	// primary keys
	rows, err = conn.Query(
		ctx,
		`
SELECT
	t.relname AS table_name,
	c.conname,
	array_agg(a.attname ORDER BY k.ord)
FROM pg_constraint c
JOIN pg_class t
	ON t.oid = c.conrelid
JOIN pg_namespace n
	ON n.oid = t.relnamespace
JOIN LATERAL unnest(c.conkey)
	WITH ORDINALITY AS k(attnum, ord)
	ON true
JOIN pg_attribute a
	ON a.attrelid = t.oid
	AND a.attnum = k.attnum
WHERE n.nspname = $1
  AND c.contype = 'p'
GROUP BY t.relname, c.conname
`,
		schemaName,
	)
	if err != nil {
		return nil, err
	}

	for rows.Next() {
		var (
			tableName string
			name      string
			columns   []string
		)

		if err := rows.Scan(
			&tableName,
			&name,
			&columns,
		); err != nil {
			rows.Close()
			return nil, err
		}

		if table, ok := result[tableName]; ok {
			table.PrimaryKey = &DBPrimaryKey{
				Name:    name,
				Columns: columns,
			}
		}
	}

	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}

	rows.Close()

	// indexes
	rows, err = conn.Query(
		ctx,
		`
SELECT
	t.relname AS table_name,
	i.relname AS index_name,
	x.indisunique,
	-- 表达式不是列，attnum 是 0，对不上 pg_attribute
	array_agg(COALESCE(a.attname::text, '(expression)') ORDER BY k.ord),
	COALESCE(pg_get_expr(x.indpred, x.indrelid), ''),
	substring(pg_get_indexdef(i.oid) FROM ' USING (.*)'),
	NOT x.indisvalid
FROM pg_class t
JOIN pg_namespace n
	ON n.oid = t.relnamespace
JOIN pg_index x
	ON x.indrelid = t.oid
JOIN pg_class i
	ON i.oid = x.indexrelid
JOIN LATERAL unnest(x.indkey)
	WITH ORDINALITY AS k(attnum, ord)
	ON true
LEFT JOIN pg_attribute a
	ON a.attrelid = t.oid
	AND a.attnum = k.attnum
WHERE n.nspname = $1
  AND t.relkind IN ('r', 'p')
  AND i.relkind IN ('i', 'I') -- I 是分区父表上的索引
GROUP BY
	t.relname,
	i.relname,
	x.indisunique,
	COALESCE(pg_get_expr(x.indpred, x.indrelid), ''),
	i.oid,
	x.indisvalid
`,
		schemaName,
	)
	if err != nil {
		return nil, err
	}

	for rows.Next() {
		var (
			tableName string
			indexName string
			unique    bool
			columns   []string
			where     string
			def       string
			invalid   bool
		)

		if err := rows.Scan(
			&tableName,
			&indexName,
			&unique,
			&columns,
			&where,
			&def,
			&invalid,
		); err != nil {
			rows.Close()
			return nil, err
		}

		table, ok := result[tableName]
		if !ok {
			continue
		}

		table.Indexes[indexName] = DBIndex{
			Name:    indexName,
			Unique:  unique,
			Columns: columns,
			Where:   where,
			Def:     def,
			Invalid: invalid,
		}
	}

	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}

	rows.Close()

	return result, nil
}

func generateMissingTableDDL(b *strings.Builder, schema *readxml.Schema, table readxml.Table) error {
	bean, err := readxml.FindBean(schema, table.Bean)
	if err != nil {
		return fmt.Errorf("%stable %s: %w", schema.At(table.Line), table.Name, err)
	}

	// CREATE TABLE
	fmt.Fprintf(
		b,
		"CREATE TABLE IF NOT EXISTS %s.%s (\n",
		quoteIdent(schema.Schema),
		quoteIdent(table.Name),
	)

	for i, v := range bean.Variables {
		columnType, defaultValue, err := sqlType(v.Type)
		if err != nil {
			return fmt.Errorf("%stable %s column %s: %w", schema.At(v.Line), table.Name, v.Name, err)
		}
		if table.PrimaryKey != nil &&
			v.Name == table.PrimaryKey.Variable &&
			table.PrimaryKey.AutoIncrement {
			// 自增主键由 IDENTITY 负责生成，不设置 DEFAULT
			defaultValue = ""
		}
		if defaultValue == "" {
			fmt.Fprintf(
				b,
				"\t%s %s NOT NULL",
				quoteIdent(readxml.SnakeCase(v.Name)),
				columnType,
			)
		} else {
			fmt.Fprintf(
				b,
				"\t%s %s NOT NULL DEFAULT %s",
				quoteIdent(readxml.SnakeCase(v.Name)),
				columnType,
				defaultValue,
			)
		}

		if i != len(bean.Variables)-1 {
			b.WriteString(",")
		}

		b.WriteString("\n")
	}

	b.WriteString(")")
	if key := partitionKey(table); key != "" {
		b.WriteString(" PARTITION BY " + key)
	}
	b.WriteString(";\n\n")
	if table.Partition != nil {
		b.WriteString("-- Parent table only. The service creates the partitions with the generated CreatePartitions; an insert fails if no partition covers its time.\n\n")
	}

	// PRIMARY KEY / IDENTITY
	if table.PrimaryKey != nil {
		if err := generatePrimaryKeyDDL(b, schema, table, table.PrimaryKey.AutoIncrement); err != nil {
			return err
		}
	}

	// INDEX
	for _, index := range table.Indexes {
		if err := generateIndexDDL(b, schema, table, index); err != nil {
			return err
		}

		b.WriteString("\n")
	}

	return nil
}

func generatePrimaryKeyDDL(
	b *strings.Builder,
	schema *readxml.Schema,
	table readxml.Table,
	addIdentity bool,
) error {
	pk := table.PrimaryKey

	var actions []string

	if addIdentity {
		identity := fmt.Sprintf(
			"ALTER COLUMN %s ADD GENERATED ALWAYS AS IDENTITY",
			quoteIdent(readxml.SnakeCase(pk.Variable)),
		)

		options, err := identityOptions(pk.Start, pk.Step)
		if err != nil {
			return fmt.Errorf("%stable %s primary key: %w", schema.At(pk.Line), table.Name, err)
		}
		identity += options

		actions = append(actions, identity)
	}

	actions = append(
		actions,
		fmt.Sprintf(
			"ADD CONSTRAINT %s PRIMARY KEY (%s)",
			quoteIdent(table.PrimaryKeyName()),
			strings.Join(quoteIdents(snakeColumns(pk.Variables())), ", "),
		),
	)

	fmt.Fprintf(
		b,
		"ALTER TABLE %s.%s\n\t%s;\n\n",
		quoteIdent(schema.Schema),
		quoteIdent(table.Name),
		strings.Join(actions, ",\n\t"),
	)
	return nil
}

func generateIndexDDL(
	b *strings.Builder,
	schema *readxml.Schema,
	table readxml.Table,
	index readxml.Index,
) error {
	columns, where, err := indexDefinition(schema, table, index)
	if err != nil {
		return err
	}

	b.WriteString("CREATE ")

	if index.Unique {
		b.WriteString("UNIQUE ")
	}

	b.WriteString("INDEX IF NOT EXISTS ")
	b.WriteString(quoteIdent(table.IndexName(index)))

	b.WriteString(" ON ")
	b.WriteString(quoteIdent(schema.Schema))
	b.WriteString(".")
	b.WriteString(quoteIdent(table.Name))
	b.WriteString(" (")

	for i, column := range columns {
		if i > 0 {
			b.WriteString(", ")
		}

		b.WriteString(quoteIdent(column))
	}

	b.WriteString(")")

	if where != "" {
		b.WriteString(" WHERE ")
		b.WriteString(where)
	}

	b.WriteString(";\n")

	return nil
}

// indexDefinition 返回索引的列（snake_case）和部分索引的条件 SQL（普通索引为空）。
// 部分索引可以不写 variable，这时建在主键上：只为了按条件挑出行，索引列本身用不上。
func indexDefinition(schema *readxml.Schema, table readxml.Table, index readxml.Index) ([]string, string, error) {
	var columns []string
	for _, column := range readxml.SplitTrimSpace(index.Variable) {
		columns = append(columns, readxml.SnakeCase(column))
	}

	if index.Where == "" {
		if len(columns) == 0 {
			return nil, "", fmt.Errorf("table %s has empty index", table.Name)
		}
		return columns, "", nil
	}

	if index.Method == "" {
		return nil, "", fmt.Errorf("table %s: partial index (where=%q) needs a method name", table.Name, index.Where)
	}
	if table.PrimaryKey == nil {
		return nil, "", fmt.Errorf("table %s has no primary key", table.Name)
	}
	bean, err := readxml.FindBean(schema, table.Bean)
	if err != nil {
		return nil, "", err
	}
	conds, err := readxml.ParseWhere(bean, table.PrimaryKey.Variable, index.Where)
	if err != nil {
		return nil, "", fmt.Errorf("table %s: %w", table.Name, err)
	}
	if len(columns) == 0 {
		columns = snakeColumns(table.PrimaryKey.Variables())
	}
	return columns, readxml.WhereSQL(conds, quoteIdent), nil
}

// indexDef 是 genddl 建出来的索引在 pg_get_indexdef 里的写法，去掉引号：它只给需要引号的列名加引号。
func indexDef(columns []string) string { return "btree (" + strings.Join(columns, ", ") + ")" }

// normalizePredicate 把条件 SQL 化成可比较的形式。PostgreSQL 存的是自己反解的写法：
// "x" = 0 存成 (x = 0)，-1 存成 '-1'::integer，所以去掉括号、引号和类型转换再比。
// 条件只有 bool 列和整数常量，去掉这些不会把两个不同的条件变成一样。
func normalizePredicate(s string) string {
	s = strings.NewReplacer("::integer", "", "::bigint", "", "::smallint", "", "(", "", ")", "", `"`, "", "'", "").Replace(s)
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

func generateAlterDDL(b *strings.Builder, schema *readxml.Schema, table readxml.Table, dbTables map[string]*DBTable) error {
	dbTable := dbTables[table.Name]
	bean, err := readxml.FindBean(schema, table.Bean)
	if err != nil {
		return fmt.Errorf("%stable %s: %w", schema.At(table.Line), table.Name, err)
	}

	if err := checkPartitionKey(schema, table, dbTable); err != nil {
		return err
	}

	// ------------------------------------------------------------
	// columns
	// ------------------------------------------------------------

	var addColumns []string

	for _, variable := range bean.Variables {
		columnName := readxml.SnakeCase(variable.Name)

		existing, exists := dbTable.Columns[columnName]
		if !exists {
			columnType, defaultValue, err := sqlType(variable.Type)
			if err != nil {
				return err
			}

			if table.PrimaryKey.AutoIncrement && variable.Name == table.PrimaryKey.Variable {
				return fmt.Errorf("%stable %s column %s: cannot add an auto-increment primary key column to an existing table; add it and number the rows by hand, then run genddl again",
					schema.At(variable.Line), table.Name, columnName)
			}

			if defaultValue == "" {
				return fmt.Errorf("%stable %s column %s: cannot add a %s column to an existing table because it has no default value; add it and fill it by hand, then run genddl again",
					schema.At(variable.Line), table.Name, columnName, columnType)
			}

			addColumns = append(
				addColumns,
				fmt.Sprintf(
					"ADD COLUMN %s %s NOT NULL DEFAULT %s",
					quoteIdent(columnName),
					columnType,
					defaultValue,
				),
			)

			continue
		}

		// 已存在字段只校验，不自动改类型。
		expectedType, _, err := sqlType(variable.Type)
		if err != nil {
			return err
		}

		if normalizeDBType(existing.DataType) != normalizeDBType(expectedType) {
			return fmt.Errorf("%stable %s column %s type mismatch: db=%s xml=%s", schema.At(variable.Line), table.Name, columnName, existing.DataType, expectedType)
		}

		if existing.IsNullable {
			return fmt.Errorf("%stable %s column %s is nullable, XML requires NOT NULL", schema.At(variable.Line), table.Name, columnName)
		}
	}

	if len(addColumns) > 0 {
		fmt.Fprintf(
			b,
			"ALTER TABLE %s.%s\n\t%s;\n\n",
			quoteIdent(schema.Schema),
			quoteIdent(table.Name),
			strings.Join(addColumns, ",\n\t"),
		)
	}

	// ------------------------------------------------------------
	// primary key / identity
	// ------------------------------------------------------------

	if table.PrimaryKey != nil {
		pkColumn := dbTable.Columns[readxml.SnakeCase(table.PrimaryKey.Variable)]
		addIdentity := table.PrimaryKey.AutoIncrement && !pkColumn.IsIdentity
		if addIdentity && pkColumn.HasDefault {
			return fmt.Errorf("%stable %s primary key column %s has a DEFAULT (serial?), so it cannot become an identity column; drop the default by hand, then run genddl again",
				schema.At(table.PrimaryKey.Line), table.Name, pkColumn.Name)
		}
		if dbTable.PrimaryKey == nil {
			if err := generatePrimaryKeyDDL(b, schema, table, addIdentity); err != nil {
				return err
			}
		} else {
			if dbTable.PrimaryKey.Name != table.PrimaryKeyName() {
				return fmt.Errorf("%stable %s primary key name mismatch: db=%s xml=%s", schema.At(table.PrimaryKey.Line), table.Name, dbTable.PrimaryKey.Name, table.PrimaryKeyName())
			}

			expected := snakeColumns(table.PrimaryKey.Variables())

			if !slices.Equal(dbTable.PrimaryKey.Columns, expected) {
				return fmt.Errorf("%stable %s primary key columns mismatch: db=%v xml=%v", schema.At(table.PrimaryKey.Line), table.Name, dbTable.PrimaryKey.Columns, expected)
			}
		}

		if addIdentity {
			columnName := readxml.SnakeCase(table.PrimaryKey.Variable)

			if dbTable.PrimaryKey != nil { // 没有主键时上面已经和主键一起加了
				options, err := identityOptions(table.PrimaryKey.Start, table.PrimaryKey.Step)
				if err != nil {
					return fmt.Errorf("%stable %s primary key: %w", schema.At(table.PrimaryKey.Line), table.Name, err)
				}

				identity := "ALTER COLUMN " + quoteIdent(columnName) +
					" ADD GENERATED ALWAYS AS IDENTITY" + options

				fmt.Fprintf(
					b,
					"ALTER TABLE %s.%s\n\t%s;\n\n",
					quoteIdent(schema.Schema),
					quoteIdent(table.Name),
					identity,
				)
			}
			b.WriteString(advanceIdentitySQL(schema.Schema, table, columnName))
		}
	}

	// ------------------------------------------------------------
	// indexes
	// ------------------------------------------------------------

	for _, index := range table.Indexes {
		existing, exists := dbTable.Indexes[table.IndexName(index)]

		if !exists {
			// 索引的名字在 schema 里是公用的：建在别的表上的同名索引会让 CREATE INDEX IF NOT EXISTS 什么都不做
			for _, other := range dbTables {
				if _, ok := other.Indexes[table.IndexName(index)]; ok {
					return fmt.Errorf("%stable %s: table %s already has an index named %s; set another one with <index name=\"...\">",
						schema.At(index.Line), table.Name, other.Name, table.IndexName(index))
				}
			}
			b.WriteString("-- This blocks writes to the table until it is done. For a large table, run it by itself as CREATE INDEX CONCURRENTLY instead.\n")
			if err := generateIndexDDL(b, schema, table, index); err != nil {
				return err
			}

			b.WriteString("\n")
			continue
		}

		expectedColumns, expectedWhere, err := indexDefinition(schema, table, index)
		if err != nil {
			return err
		}

		if existing.Unique != index.Unique || !slices.Equal(existing.Columns, expectedColumns) ||
			normalizePredicate(existing.Where) != normalizePredicate(expectedWhere) {
			return fmt.Errorf("%stable %s index %s definition mismatch: db unique=%v columns=%v where=%q, xml unique=%v columns=%v where=%q",
				schema.At(index.Line), table.Name, table.IndexName(index),
				existing.Unique, existing.Columns, existing.Where, index.Unique, expectedColumns, expectedWhere)
		}
		// 列、唯一、条件都对得上，还可能不是 btree、带 DESC 或者别的运算符类、排序规则。后面的 WITH (fillfactor=...) 不管
		if want := indexDef(expectedColumns); !strings.HasPrefix(strings.ReplaceAll(existing.Def, `"`, ""), want) {
			return fmt.Errorf("%stable %s index %s definition mismatch: db=%q xml=%q", schema.At(index.Line), table.Name, table.IndexName(index), existing.Def, want)
		}
		if existing.Invalid {
			return fmt.Errorf("%stable %s index %s is INVALID (CREATE INDEX CONCURRENTLY failed or is still running); wait for it, or drop the index and create it again",
				schema.At(index.Line), table.Name, table.IndexName(index))
		}
	}

	return nil
}

// advanceIdentitySQL 让刚加上的 identity 从已有的行后面接着发：ADD GENERATED 不看表里的数据，从 START 开始会撞上已有的主键。
// 下一个值仍然是 start 加整数个 step；空表、已有的值都在 start 前面时没有行满足 HAVING，保持从 start 开始。
func advanceIdentitySQL(schemaName string, table readxml.Table, column string) string {
	start, step := max(table.PrimaryKey.Start, 1), max(table.PrimaryKey.Step, 1)
	name := quoteIdent(schemaName) + "." + quoteIdent(table.Name)
	col := quoteIdent(column)
	return fmt.Sprintf(
		"SELECT setval(pg_get_serial_sequence('%s', '%s'), %d + ((max(%s) - %d) / %d + 1) * %d, false)\nFROM %s\nHAVING max(%s) >= %d;\n\n",
		strings.ReplaceAll(name, "'", "''"), column, start, col, start, step, step, name, col, start,
	)
}

// identityOptions 生成 ADD GENERATED ALWAYS AS IDENTITY 后面的选项。
// step <= 1 时省略 INCREMENT BY（PostgreSQL 默认就是 1）。
func identityOptions(start, step int64) (string, error) {
	if step < 0 {
		return "", fmt.Errorf("step must be >= 0")
	}

	var parts []string
	if start != 0 {
		parts = append(parts, fmt.Sprintf("START WITH %d", start))
	}
	if step > 1 {
		parts = append(parts, fmt.Sprintf("INCREMENT BY %d", step))
	}
	if len(parts) == 0 {
		return "", nil
	}
	return " (" + strings.Join(parts, " ") + ")", nil
}

func sqlType(goType string) (columnType string, defaultValue string, err error) {
	switch goType {
	case "int64":
		return "BIGINT", "0", nil

	case "int32":
		return "INTEGER", "0", nil

	case "int16":
		return "SMALLINT", "0", nil

	case "int8":
		return "SMALLINT", "0", nil

	case "string":
		return "TEXT", "''", nil

	case "bool":
		return "BOOLEAN", "false", nil

	case "float32":
		return "REAL", "0", nil

	case "float64":
		return "DOUBLE PRECISION", "0", nil

	default:
		if _, ok := readxml.VectorDims(goType); ok {
			return goType, "", nil // pgvector 的类型，没有合理的默认值
		}
		return "", "", fmt.Errorf("unsupported Go type %q", goType)
	}
}

func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func quoteIdents(names []string) []string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = quoteIdent(name)
	}
	return quoted
}

func normalizeDBType(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}
