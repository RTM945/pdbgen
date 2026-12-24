package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"

	"pdbgen/readxml"
)

// checkSymbols 检查生成的代码里没有重复声明：同一个类型的方法之间（列 state 的 SetState 和列 setState 的 getter），
// 整个包的类型、函数、常量之间（不同的表也会撞，也会撞上 dbNameFile 里的）。直接看生成出来的代码里声明了什么，
// 不另外维护一份名字的规则，改模板不用跟着改这里。files 是文件名 → 内容。
func checkSymbols(schema *readxml.Schema, files map[string][]byte) []string {
	common, err := declaredNames(files[dbNameFile])
	if err != nil {
		return []string{fmt.Sprintf("%s: %v", dbNameFile, err)}
	}
	var errs []string
	owners := map[string]readxml.Table{} // 名字（方法是 类型.方法）→ 哪张表生成的
	for _, table := range schema.Tables {
		names, err := declaredNames(files[fileName(table.Name)])
		if err != nil {
			errs = append(errs, schema.At(table.Line)+fmt.Sprintf("table %q: %v", table.Name, err))
			continue
		}
		for _, name := range names {
			first, ok := owners[name]
			inCommon := slices.Contains(common, name)
			if !ok && !inCommon {
				owners[name] = table
				continue
			}
			line, from := symbolSources(schema, table, name)
			if inCommon {
				from = append([]string{dbNameFile}, from...)
			} else if first.Name != table.Name {
				_, other := symbolSources(schema, first, name)
				from = append(other, from...)
			}
			errs = append(errs, schema.At(line)+fmt.Sprintf("table %q: the generated name %s is declared twice (%s); rename one of them",
				table.Name, name, strings.Join(from, ", ")))
		}
	}
	return errs
}

// declaredNames 返回一个 Go 文件在包一级声明的名字，方法写成 类型.方法。
func declaredNames(src []byte) ([]string, error) {
	f, err := parser.ParseFile(token.NewFileSet(), "", src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			name := d.Name.Name
			if d.Recv != nil {
				typ := d.Recv.List[0].Type
				if star, ok := typ.(*ast.StarExpr); ok {
					typ = star.X
				}
				name = typ.(*ast.Ident).Name + "." + name // 生成的接收者只有 T 和 *T 两种
			}
			names = append(names, name)
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					names = append(names, s.Name.Name)
				case *ast.ValueSpec:
					for _, id := range s.Names {
						names = append(names, id.Name)
					}
				}
			}
		}
	}
	return slices.DeleteFunc(names, func(n string) bool { return n == "_" }), nil // var _ dbctx.Owned = ...
}

// symbolSources 找出 table 里是 bean 的名字、哪几列、哪个部分索引的 method 生成了 name，以及最后一处的行号；都不是时算在表上。
func symbolSources(schema *readxml.Schema, table readxml.Table, name string) (line int, from []string) {
	line = table.Line
	add := func(l int, what, value string) {
		line = l
		from = append(from, fmt.Sprintf("table %q %s %q on line %d", table.Name, what, value, l))
	}
	typ, method, isMethod := strings.Cut(name, ".")
	bean, _ := readxml.FindBean(schema, table.Bean) // readxml.Check 检查过
	typeName := readxml.PascalCase(table.Bean)
	if name == typeName {
		add(bean.Line, "bean", bean.Name)
	}
	for _, v := range bean.Variables {
		pascal := readxml.PascalCase(v.Name)
		if isMethod && typ == typeName && (method == pascal || method == "Set"+pascal) || name == "dirty"+typeName+pascal {
			add(v.Line, "column", v.Name)
		}
	}
	for _, index := range table.Indexes {
		if index.Method != "" && isMethod && typ != typeName && (method == "Get"+index.Method || method == "List"+index.Method) {
			add(index.Line, "index method", index.Method)
		}
	}
	if from == nil {
		from = []string{fmt.Sprintf("table %q on line %d", table.Name, table.Line)}
	}
	return line, from
}
