//go:build linux

package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"hash/fnv"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// A fault is one small mistake at one place. It exists twice: as calls of the package planted in the one program that
// holds them all, and as a change of the source that a person can read (patch).
type fault struct {
	n                int // its number in the planted program
	name             string
	file, fn, kind   string
	line             int
	was              string // the line that it is on
	order            float64
	laid, read       []edit
	elsewhere        []elsewhere // the other places of a constant with a name
	elsewhereRead    []elsewhere
	doesNotBuild     bool
	belongsTo        string // the package's folder
	place, placeEnds int
}

type elsewhere struct {
	file string
	edit edit
}

// An edit puts text before and after a piece of the source, or in its place.
type edit struct {
	from, to      int
	before, after string
	instead       bool
	layer         int // which of two edits of the same piece is outside: the lower one
}

// The kinds, and what each does.
const (
	never   = "never"      // a condition that never holds
	always  = "always"     // a condition that always holds
	half    = "half"       // one side of an && or || is not looked at
	turned  = "turned"     // the opposite answer is given back
	bound   = "bound"      // < for <=, > for >=, and the reverse
	leftOut = "left-out"   // a call does not happen
	unset   = "unset"      // a value is not written down
	header  = "header"     // a header is not set, or not taken away
	lost    = "error-lost" // an error is not noticed, or not passed on
	twice   = "twice"      // a number that decides something is doubled
	sign    = "sign"       // plus for minus, and the reverse
	lock    = "lock"       // a lock is not taken, in the whole function
	shift   = "shift"      // no fault: one more random number is drawn, and nobody may notice
)

type pkg struct {
	ImportPath, Dir, Export         string
	GoFiles, Imports, TestImports   []string
	XTestImports, TestGoFiles, Deps []string
	XTestGoFiles                    []string
}

func list(root string, args ...string) ([]pkg, error) {
	c := exec.Command("go", append([]string{"list", "-json=ImportPath,Dir,Export,GoFiles,Imports,TestImports,XTestImports,TestGoFiles,XTestGoFiles,Deps"}, args...)...)
	c.Dir, c.Stderr = root, os.Stderr
	out, err := c.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w", err)
	}
	var all []pkg
	for d := json.NewDecoder(bytes.NewReader(out)); ; {
		var p pkg
		if err := d.Decode(&p); err == io.EOF {
			return all, nil
		} else if err != nil {
			return nil, err
		}
		all = append(all, p)
	}
}

// find is every fault that can be planted in the packages, in the order of the source, and the planted text of each file.
func find(root string, folders []string) ([]*fault, error) {
	var args []string
	for _, f := range folders {
		args = append(args, "./"+f)
	}
	deps, err := list(root, append([]string{"-deps", "-export"}, args...)...)
	if err != nil {
		return nil, err
	}
	exports := map[string]string{}
	for _, p := range deps {
		exports[p.ImportPath] = p.Export
	}
	var all []*fault
	for _, folder := range folders {
		i := slices.IndexFunc(deps, func(p pkg) bool { return p.Dir == filepath.Join(root, folder) })
		if i < 0 {
			return nil, fmt.Errorf("%s is no package", folder)
		}
		found, err := findIn(root, folder, deps[i], exports)
		if err != nil {
			return nil, err
		}
		all = append(all, found...)
	}
	for n, f := range all {
		f.n = n
	}
	rank(all)
	return all, nil
}

// rank gives each fault its place in the order of planting: first one for each function, then further ones, more of
// them for a function in which there is more to break. What is not edited keeps its order when something else is.
func rank(all []*fault) {
	in := map[string][]*fault{}
	for _, f := range all {
		in[f.file+f.fn] = append(in[f.file+f.fn], f)
	}
	for fn, faults := range in {
		slices.SortStableFunc(faults, func(a, b *fault) int { return cmp.Compare(chance(a.kind+a.was+a.fn), chance(b.kind+b.was+b.fn)) })
		// Two of a kind do not follow each other while there is another kind.
		var dealt []*fault
		used := map[string]int{}
		for len(faults) > 0 {
			next := 0
			for i, f := range faults {
				if used[f.kind] < used[faults[next].kind] {
					next = i
				}
			}
			used[faults[next].kind]++
			dealt = append(dealt, faults[next])
			faults = slices.Delete(faults, next, next+1)
		}
		for i, f := range dealt {
			f.order = float64(i)/math.Sqrt(float64(len(dealt))) + chance(fn)/1000
		}
	}
}

// chance is a number from 0 to 1 that is always the same for a text.
func chance(text string) float64 {
	h := fnv.New64a()
	h.Write([]byte(text))
	x := h.Sum64()
	x ^= x >> 33
	x *= 0xff51afd7ed558ccd
	x ^= x >> 33
	return float64(x>>11) / (1 << 53)
}

type finder struct {
	fset    *token.FileSet
	info    *types.Info
	pkg     *types.Package
	src     []byte
	file    string
	folder  string
	base    token.Pos
	imports map[string]string // import path -> its name in this file
	fn      string
	silent  map[types.Object]bool // functions that only write the log
	consts  map[types.Object]*fault
	unruly  map[types.Object]bool // constants that are names of states and not measures
	all     *[]*fault
	stack   []ast.Node
	locks   map[string]*fault
}

func findIn(root, folder string, p pkg, exports map[string]string) ([]*fault, error) {
	fset := token.NewFileSet()
	var files []*ast.File
	texts := map[*ast.File][]byte{}
	for _, name := range p.GoFiles {
		text, err := os.ReadFile(filepath.Join(p.Dir, name))
		if err != nil {
			return nil, err
		}
		f, err := parser.ParseFile(fset, name, text, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		files, texts[f] = append(files, f), text
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{}}
	look := func(path string) (io.ReadCloser, error) { return os.Open(exports[path]) }
	checked, err := (&types.Config{Importer: importer.ForCompiler(fset, "gc", look), FakeImportC: true}).Check(p.ImportPath, fset, files, info)
	if err != nil {
		return nil, err
	}
	var all []*fault
	x := &finder{fset: fset, info: info, pkg: checked, folder: folder, all: &all, silent: map[types.Object]bool{}, consts: map[types.Object]*fault{}, unruly: map[types.Object]bool{}}
	x.findSilent(files)
	for _, f := range files {
		x.src, x.file = texts[f], filepath.Join(folder, fset.File(f.Pos()).Name())
		x.base = f.FileStart
		x.imports = map[string]string{}
		for _, i := range f.Imports {
			path := strings.Trim(i.Path.Value, `"`)
			if i.Name != nil {
				x.imports[path] = i.Name.Name
			} else if at := slices.IndexFunc(checked.Imports(), func(p *types.Package) bool { return p.Path() == path }); at >= 0 {
				x.imports[path] = checked.Imports()[at].Name()
			}
		}
		if ast.IsGenerated(f) {
			continue
		}
		for _, d := range f.Decls {
			x.locks = map[string]*fault{}
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Body == nil || x.onlyText(d) {
					continue
				}
				x.fn = nameOf(d)
				if len(d.Body.List) > 0 {
					at := x.at(d.Body.List[0].Pos())
					x.add(shift, d.Body.List[0], edit{from: at, to: at, before: "planted_.Shift(%d); ", layer: -1})
				}
				x.walk(d.Body)
				for key, f := range x.locks { // one that is given back elsewhere is left alone
					if !strings.HasSuffix(key, "Unlock") && len(f.laid) < 2 {
						f.laid = nil
					}
				}
			case *ast.GenDecl:
				x.fn = "(package)"
				if d.Tok == token.VAR {
					x.walk(d)
				}
			}
		}
	}
	return slices.DeleteFunc(all, func(f *fault) bool { return f.laid == nil }), nil
}

func nameOf(d *ast.FuncDecl) string {
	if d.Recv == nil || len(d.Recv.List) == 0 {
		return d.Name.Name
	}
	t := d.Recv.List[0].Type
	if s, ok := t.(*ast.StarExpr); ok {
		t = s.X
	}
	if i, ok := t.(*ast.IndexExpr); ok {
		t = i.X
	}
	if i, ok := t.(*ast.Ident); ok {
		return i.Name + "." + d.Name.Name
	}
	return d.Name.Name
}

func (x *finder) at(p token.Pos) int { return int(p - x.base) }

func (x *finder) text(n ast.Node) string { return string(x.src[x.at(n.Pos()):x.at(n.End())]) }

func (x *finder) add(kind string, at ast.Node, laid edit, read ...edit) *fault {
	line := x.fset.Position(at.Pos())
	from := bytes.LastIndexByte(x.src[:x.at(at.Pos())], '\n') + 1
	was, _, _ := strings.Cut(string(x.src[from:]), "\n")
	f := &fault{file: x.file, fn: x.fn, kind: kind, line: line.Line, was: strings.Join(strings.Fields(was), " "), belongsTo: x.folder,
		name: fmt.Sprintf("%s:%d:%d:%s", x.file, line.Line, line.Column, kind), laid: []edit{laid}, read: read, place: x.at(at.Pos()), placeEnds: x.at(at.End())}
	*x.all = append(*x.all, f)
	return f
}

// wrap puts a call of planted around an expression. read is what a person would have written, with %s for the expression.
func (x *finder) wrap(kind, call string, e ast.Expr, layer int, read string) *fault {
	from, to := x.at(e.Pos()), x.at(e.End())
	before, after, _ := strings.Cut(read, "%s")
	return x.add(kind, e, edit{from: from, to: to, before: "planted_." + call + "(%d, ", after: ")", layer: layer}, edit{from: from, to: to, before: before, after: after})
}

// skip leaves a statement out. One that ends a context stays: go vet would see that it is gone.
func (x *finder) skip(kind string, s ast.Stmt) *fault {
	from, to := x.at(s.Pos()), x.at(s.End())
	ends := false
	ast.Inspect(s, func(n ast.Node) bool {
		if i, ok := n.(*ast.Ident); ok && x.info.Uses[i] != nil {
			ends = ends || strings.HasPrefix(types.TypeString(x.info.Uses[i].Type(), nil), "context.Cancel")
		}
		return true
	})
	if ends {
		return &fault{}
	}
	return x.add(kind, s, edit{from: from, to: to, before: "if planted_.Do(%d) { ", after: " }"}, edit{from: from, to: to, before: "if false { ", after: " }"})
}

func (x *finder) walk(root ast.Node) {
	ast.Inspect(root, func(n ast.Node) bool {
		if n == nil {
			x.stack = x.stack[:len(x.stack)-1]
			return true
		}
		if !x.visit(n) {
			return false
		}
		x.stack = append(x.stack, n)
		return true
	})
}

func (x *finder) parent() ast.Node {
	if len(x.stack) == 0 {
		return nil
	}
	return x.stack[len(x.stack)-1]
}

// inAList is whether a statement stands by itself, and not in the head of an if or a for.
func (x *finder) inAList(s ast.Stmt) bool {
	switch p := x.parent().(type) {
	case *ast.BlockStmt:
		return true
	case *ast.CaseClause:
		return slices.Contains(p.Body, s)
	case *ast.CommClause:
		return p.Comm != s
	}
	return false
}

func (x *finder) isBool(e ast.Expr) bool {
	t := x.info.Types[e]
	return t.Value == nil && t.Type != nil && (t.Type == types.Typ[types.Bool] || t.Type == types.Typ[types.UntypedBool])
}

func (x *finder) isError(e ast.Expr) bool {
	t := x.info.Types[e].Type
	return t != nil && types.Identical(t, types.Universe.Lookup("error").Type())
}

func isNil(e ast.Expr) bool {
	i, ok := ast.Unparen(e).(*ast.Ident)
	return ok && i.Name == "nil"
}

// aboutAnError is != for err != nil, == for err == nil, and ILLEGAL for the rest.
func (x *finder) aboutAnError(e ast.Expr) token.Token {
	if b, ok := ast.Unparen(e).(*ast.BinaryExpr); ok && (b.Op == token.NEQ || b.Op == token.EQL) && isNil(b.Y) && x.isError(b.X) {
		return b.Op
	}
	return token.ILLEGAL
}

func (x *finder) condition(e ast.Expr, opposite bool) {
	if e == nil || !x.isBool(e) {
		return
	}
	switch x.aboutAnError(e) {
	case token.NEQ:
		x.wrap(lost, "False", e, 0, "false && (%s)")
		return
	case token.EQL:
		x.wrap(lost, "True", e, 0, "true || (%s)")
		return
	}
	x.wrap(never, "False", e, 0, "false && (%s)")
	if opposite {
		x.wrap(always, "True", e, 1, "true || (%s)")
	}
}

func (x *finder) visit(n ast.Node) bool {
	switch n := n.(type) {
	case *ast.GenDecl:
		return n.Tok == token.VAR
	case *ast.IfStmt:
		if x.saysOnly(n) {
			return false
		}
		x.condition(n.Cond, true)
	case *ast.ForStmt:
		x.condition(n.Cond, false)
	case *ast.SwitchStmt:
		if n.Tag == nil {
			for _, c := range n.Body.List {
				for _, e := range c.(*ast.CaseClause).List {
					x.condition(e, false)
				}
			}
		}
	case *ast.ExprStmt:
		call, ok := n.X.(*ast.CallExpr)
		if !ok || !x.inAList(n) {
			break
		}
		if x.says(call) {
			return false
		}
		x.call(n, call, false)
	case *ast.DeferStmt:
		x.call(n, n.Call, true)
	case *ast.GoStmt:
		x.skip(leftOut, n)
	case *ast.SendStmt:
		if x.inAList(n) {
			x.skip(leftOut, n)
		}
	case *ast.IncDecStmt:
		if x.inAList(n) {
			x.skip(unset, n)
		}
	case *ast.AssignStmt:
		blank := !slices.ContainsFunc(n.Lhs, func(e ast.Expr) bool { i, ok := e.(*ast.Ident); return !ok || i.Name != "_" })
		if n.Tok != token.DEFINE && !blank && x.inAList(n) {
			x.skip(unset, n)
		}
	case *ast.ReturnStmt:
		x.answers(n)
	case ast.Expr:
		if c, ok := n.(*ast.CallExpr); ok && x.says(c) {
			return false // the words of the log
		}
		if t := x.info.Types[n]; t.Value != nil {
			x.number(n, t)
			return false // a constant is one thing
		}
		if b, ok := n.(*ast.BinaryExpr); ok {
			x.binary(b)
		}
	}
	return true
}

func (x *finder) answers(s *ast.ReturnStmt) {
	for _, e := range s.Results {
		t := x.info.Types[e]
		switch {
		case x.isError(e) && !isNil(e):
			x.wrap(lost, "Lost", e, 0, "func(error) error { return nil }(%s)")
		case t.Value != nil && t.Value.Kind() == constant.Bool && (t.Type == types.Typ[types.Bool] || t.Type == types.Typ[types.UntypedBool]):
			x.wrap(turned, "Not", e, 0, "!(%s)")
		case x.isBool(e):
			if x.aboutAnError(e) == token.ILLEGAL {
				x.wrap(turned, "Not", e, 0, "!(%s)")
			}
		}
	}
}

func (x *finder) binary(b *ast.BinaryExpr) {
	swap := func(kind, call string, now token.Token) {
		at := x.at(b.OpPos)
		f := x.wrap(kind, call, b, 2, "%s")
		op := edit{from: at, to: at + len(b.Op.String()), instead: true}
		op.before = ","
		f.laid = append(f.laid, op)
		op.before = now.String()
		f.read = []edit{op}
	}
	switch b.Op {
	case token.LAND, token.LOR:
		if !x.isBool(b) {
			return
		}
		for _, e := range []ast.Expr{b.X, b.Y} {
			if in, ok := ast.Unparen(e).(*ast.BinaryExpr); ok && in.Op == b.Op || !x.isBool(e) {
				continue // its own halves are looked at by themselves
			}
			if b.Op == token.LAND {
				x.wrap(half, "True", e, 1, "(true || (%s))")
			} else {
				x.wrap(half, "False", e, 1, "(false && (%s))")
			}
		}
	case token.LSS:
		swap(bound, "Less", token.LEQ)
	case token.LEQ:
		swap(bound, "Most", token.LSS)
	case token.GTR:
		swap(bound, "More", token.GEQ)
	case token.GEQ:
		swap(bound, "Least", token.GTR)
	case token.ADD, token.SUB:
		if t, ok := x.info.Types[b].Type.Underlying().(*types.Basic); !ok || t.Info()&types.IsNumeric == 0 || t.Info()&types.IsComplex != 0 || x.isAnIndex(b) {
			return
		}
		if b.Op == token.ADD {
			swap(sign, "Sum", token.SUB)
		} else {
			swap(sign, "Rest", token.ADD)
		}
	}
}

// isAnIndex is whether a number says where something lies, and not how much there is of it.
func (x *finder) isAnIndex(n ast.Expr) bool {
	at := ast.Node(n)
	for i := len(x.stack) - 1; i >= 0; i-- {
		switch p := x.stack[i].(type) {
		case *ast.IndexExpr:
			return p.Index == at
		case *ast.SliceExpr:
			return p.X != at
		case *ast.CallExpr, ast.Stmt:
			return false
		}
		at = x.stack[i]
	}
	return false
}

// number doubles a constant that is a measure: a time, a share, a count. The number of a status, a state or a letter is none.
func (x *finder) number(e ast.Expr, t types.TypeAndValue) {
	b, ok := t.Type.Underlying().(*types.Basic)
	if !ok || b.Info()&types.IsNumeric == 0 || b.Info()&types.IsComplex != 0 || b.Kind() == types.Uint8 || b.Kind() == types.Int32 || constant.Sign(t.Value) <= 0 {
		return
	}
	named, isNamed := t.Type.(*types.Named)
	span := isNamed && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "time" && named.Obj().Name() == "Duration"
	if isNamed && !span {
		return
	}
	value, _ := constant.Float64Val(constant.ToFloat(t.Value))
	isCount := !span && b.Info()&types.IsInteger != 0
	if isCount && value >= 100 && value < 600 { // most are the numbers of a status
		return
	}
	if limit := map[types.BasicKind]float64{types.Int8: 1 << 6, types.Int16: 1 << 14, types.Uint16: 1 << 15, types.Uint32: 1 << 31, types.Int: 1 << 62, types.Int64: 1 << 62, types.Uint: 1 << 63, types.Uint64: 1 << 63}[b.Kind()]; limit > 0 && value >= limit {
		return
	}
	switch p := x.parent().(type) {
	case *ast.BinaryExpr:
		switch p.Op {
		case token.SHL, token.SHR, token.AND, token.OR, token.XOR, token.AND_NOT, token.REM:
			return
		}
	case *ast.AssignStmt:
		switch p.Tok {
		case token.SHL_ASSIGN, token.SHR_ASSIGN, token.AND_ASSIGN, token.OR_ASSIGN, token.XOR_ASSIGN, token.REM_ASSIGN:
			return
		}
	case *ast.CaseClause, *ast.IndexExpr, *ast.SliceExpr, *ast.ArrayType:
		return
	case *ast.KeyValueExpr:
		if p.Key == e {
			return
		}
	case *ast.CallExpr:
		if x.neverAMeasure(p) {
			return
		}
	}
	if x.isAnIndex(e) {
		return
	}
	// A constant with a name is one rule, wherever it is used.
	var rule types.Object
	ast.Inspect(e, func(n ast.Node) bool {
		if i, ok := n.(*ast.Ident); ok {
			if c, ok := x.info.Uses[i].(*types.Const); ok && c.Pkg() == x.pkg && rule == nil {
				rule = c
			}
		}
		return true
	})
	if rule == nil && isCount && value < 2 {
		return
	}
	if rule != nil && x.unruly[rule] {
		return
	}
	call := "Twice[" + types.TypeString(t.Type, func(p *types.Package) string { return x.imports[p.Path()] }) + "]"
	if span && x.imports["time"] == "" {
		return
	}
	f := x.wrap(twice, call, e, 3, "2 * (%s)")
	if rule == nil {
		return
	}
	if first := x.consts[rule]; first != nil {
		first.more(x.file, f)
		*x.all = (*x.all)[:len(*x.all)-1]
		return
	}
	x.consts[rule] = f
}

// more adds a further place to a fault, which may be in another file.
func (f *fault) more(file string, other *fault) {
	for _, e := range other.laid {
		f.elsewhere = append(f.elsewhere, elsewhere{file, e})
	}
	for _, e := range other.read {
		f.elsewhereRead = append(f.elsewhereRead, elsewhere{file, e})
	}
}

func (x *finder) callee(c *ast.CallExpr) types.Object {
	switch f := ast.Unparen(c.Fun).(type) {
	case *ast.Ident:
		return x.info.Uses[f]
	case *ast.SelectorExpr:
		return x.info.Uses[f.Sel]
	}
	return nil
}

func (x *finder) from(c *ast.CallExpr) (path, name string) {
	o := x.callee(c)
	if o == nil {
		return "", ""
	}
	if o.Pkg() != nil {
		path = o.Pkg().Path()
	}
	return path, o.Name()
}

// neverAMeasure is a call whose numbers are a base, a permission, a buffer or a precision.
func (x *finder) neverAMeasure(c *ast.CallExpr) bool {
	path, name := x.from(c)
	switch path {
	case "strconv", "bufio", "os", "io/fs", "encoding/binary", "math/bits", "unicode/utf8", "text/tabwriter", "syscall", "golang.org/x/sys/unix":
		return true
	case "strings", "bytes":
		return name == "Repeat" || strings.HasPrefix(name, "Split")
	}
	return path == "" && (name == "make" || name == "new" || name == "cap")
}

// says is whether a call only tells somebody something in words that no program reads: a line of the log, or a text
// without a figure in it.
func (x *finder) says(c *ast.CallExpr) bool {
	o := x.callee(c)
	if o == nil {
		return false
	}
	if x.silent[o] {
		return true
	}
	path, name := x.from(c)
	switch {
	case path == "log" || strings.HasSuffix(path, "/internal/daemonlog"):
		return !strings.HasPrefix(name, "New")
	case path == "log/slog":
		return slices.Contains([]string{"Debug", "Info", "Warn", "Error", "DebugContext", "InfoContext", "WarnContext", "ErrorContext", "Log", "LogAttrs"}, name)
	case path == "fmt" && (strings.HasPrefix(name, "Fprint") || strings.HasPrefix(name, "Print")):
		args := c.Args
		if strings.HasPrefix(name, "F") {
			args = args[1:]
		}
		return !slices.ContainsFunc(args, func(e ast.Expr) bool { return x.info.Types[e].Value == nil })
	}
	return false
}

// saysOnly is an if that decides about words alone.
func (x *finder) saysOnly(n ast.Stmt) bool {
	switch n := n.(type) {
	case *ast.IfStmt:
		return n.Init == nil && x.saysOnly(n.Body) && (n.Else == nil || x.saysOnly(n.Else))
	case *ast.BlockStmt:
		return !slices.ContainsFunc(n.List, func(s ast.Stmt) bool { return !x.saysOnly(s) })
	case *ast.ExprStmt:
		c, ok := n.X.(*ast.CallExpr)
		return ok && x.says(c)
	case *ast.ReturnStmt:
		return false
	}
	return false
}

// findSilent finds the functions of the package that write the log and do nothing else, and the constants that are names.
func (x *finder) findSilent(files []*ast.File) {
	var funcs []*ast.FuncDecl
	for _, f := range files {
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Body != nil && d.Type.Results == nil {
					funcs = append(funcs, d)
				}
			case *ast.GenDecl:
				counts := false
				ast.Inspect(d, func(n ast.Node) bool {
					i, ok := n.(*ast.Ident)
					counts = counts || ok && i.Name == "iota"
					return true
				})
				for _, s := range d.Specs {
					if v, ok := s.(*ast.ValueSpec); ok && d.Tok == token.CONST && counts {
						for _, name := range v.Names {
							x.unruly[x.info.Defs[name]] = true
						}
					}
				}
			}
		}
	}
	for again := true; again; {
		again = false
		for _, d := range funcs {
			if o := x.info.Defs[d.Name]; !x.silent[o] && x.onlyLogs(d.Body) {
				x.silent[o], again = true, true
			}
		}
	}
}

func (x *finder) onlyLogs(b *ast.BlockStmt) bool {
	logs, more := false, false
	ast.Inspect(b, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ExprStmt:
			c, ok := n.X.(*ast.CallExpr)
			if ok && x.says(c) {
				if path, _ := x.from(c); path != "fmt" {
					logs = true
				}
				return false
			}
			more = true
		case *ast.AssignStmt:
			for _, e := range n.Lhs {
				if i, ok := e.(*ast.Ident); !ok || i.Name != "_" && x.info.Defs[i] == nil && x.info.Uses[i] != nil && x.info.Uses[i].Parent() == x.pkg.Scope() {
					more = true
				}
			}
		case *ast.GoStmt, *ast.DeferStmt, *ast.SendStmt, *ast.IncDecStmt, *ast.FuncLit:
			more = true
		}
		return !more
	})
	return logs && !more
}

// onlyText is a function that turns something into words, or only writes the log.
func (x *finder) onlyText(d *ast.FuncDecl) bool {
	if x.silent[x.info.Defs[d.Name]] || slices.Contains([]string{"String", "GoString", "Error", "LogValue"}, d.Name.Name) && d.Recv != nil {
		return true
	}
	if d.Type.Results != nil && len(d.Type.Results.List) == 1 && len(d.Body.List) == 1 {
		if i, ok := d.Type.Results.List[0].Type.(*ast.Ident); ok && i.Name == "string" {
			if r, ok := d.Body.List[0].(*ast.ReturnStmt); ok && len(r.Results) == 1 {
				return x.info.Types[r.Results[0]].Value != nil
			}
		}
	}
	return !slices.ContainsFunc(d.Body.List, func(s ast.Stmt) bool { return !x.saysOnly(s) })
}

var tidies = regexp.MustCompile(`^(Close|CloseIdleConnections|CloseWithError|Stop|Remove|RemoveAll|cancel|stop|Done|Add|Wait|KeepAlive|Helper|SetDeadline|SetReadDeadline|SetWriteDeadline)$`)

// call is a statement that is a call: left out as a whole, but for what only tidies up, which nobody would notice.
func (x *finder) call(s ast.Stmt, c *ast.CallExpr, deferred bool) {
	path, name := x.from(c)
	if sel, ok := ast.Unparen(c.Fun).(*ast.SelectorExpr); ok && path == "sync" && len(c.Args) == 0 {
		if plain, r := strings.CutPrefix(name, "R"); plain == "Lock" || plain == "Unlock" {
			key := fmt.Sprint(x.text(sel.X), r)
			f := x.locks[key]
			if f == nil && plain == "Lock" {
				x.locks[key] = x.skip(lock, s)
			} else if f != nil {
				g := x.skip(lock, s)
				f.laid, f.read = append(f.laid, g.laid...), append(f.read, g.read...)
				*x.all = (*x.all)[:len(*x.all)-1]
			}
			return
		}
	}
	switch o := x.callee(c).(type) {
	case *types.Builtin:
		if o.Name() == "panic" || o.Name() == "recover" || o.Name() == "print" || o.Name() == "println" {
			return
		}
	}
	if deferred && tidies.MatchString(name) || path == "sync" && (name == "Add" || name == "Done" || name == "Wait") || path == "runtime" || path == "context" {
		return
	}
	if path == "net/http" && (name == "Set" || name == "Add" || name == "Del") {
		x.skip(header, s)
		return
	}
	x.skip(leftOut, s)
}
