package analyze

import (
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"go/types"
	"path"
	"sort"
	"strings"

	"vibede/internal/workspace"
)

// Go calls resolve through go/types: the entry file's package is type-checked
// together with the module packages it imports (from source), so `x.M()`,
// `pkg.F()` and calls into sibling files reach the exact declaration.
// Packages outside the module are empty stand-ins; their calls keep the
// documented library costs.

// goSrcFile is one parsed Go file.
type goSrcFile struct {
	rel  string
	src  []byte
	file *ast.File
	err  error // parse error, reported as a note
	pkg  *goPkg
}

// goPkg is one type-checked package. It is read-only once checked.
type goPkg struct {
	path   string
	files  []*goSrcFile
	types  *types.Package
	info   *types.Info
	decls  map[*types.Func]goDecl
	consts map[string]bool // package-level integer constants
}

type goDecl struct {
	fd   *ast.FuncDecl
	file *goSrcFile
}

// goView is what one Go analysis may call into: the entry file's package and
// every module package loaded with it.
type goView struct {
	fset  *token.FileSet
	entry *goPkg
	pkgs  map[*types.Package]*goPkg
}

// file returns the view's parse of rel when it was made from src, the bytes
// being analyzed; otherwise the caller parses src itself.
func (v *goView) file(rel string, src []byte) *goSrcFile {
	if v == nil || v.entry == nil {
		return nil
	}
	for _, f := range v.entry.files {
		if f.rel == rel && string(f.src) == string(src) {
			return f
		}
	}
	return nil
}

func (v *goView) decl(obj types.Object) (goDecl, bool) {
	fn, ok := obj.(*types.Func)
	if !ok || fn.Pkg() == nil {
		return goDecl{}, false
	}
	fn = fn.Origin()
	p := v.pkgs[fn.Pkg()]
	if p == nil {
		return goDecl{}, false
	}
	d, ok := p.decls[fn]
	return d, ok
}

// checkGoPackage type-checks files as package importPath. Type errors are
// expected (stand-in imports) and ignored: whatever resolves is used.
func checkGoPackage(fset *token.FileSet, importPath string, files []*goSrcFile, imp types.Importer) *goPkg {
	p := &goPkg{
		path:   importPath,
		files:  files,
		decls:  make(map[*types.Func]goDecl),
		consts: make(map[string]bool),
		info: &types.Info{
			Defs:       make(map[*ast.Ident]types.Object),
			Uses:       make(map[*ast.Ident]types.Object),
			Selections: make(map[*ast.SelectorExpr]*types.Selection),
		},
	}
	asts := make([]*ast.File, 0, len(files))
	for _, f := range files {
		f.pkg = p
		asts = append(asts, f.file)
	}
	conf := types.Config{Importer: imp, Error: func(error) {}, FakeImportC: true}
	p.types, _ = conf.Check(importPath, fset, asts, p.info)
	for _, f := range files {
		for k := range collectGoConsts(f.file) {
			p.consts[k] = true
		}
		for _, d := range f.file.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			if fn, ok := p.info.Defs[fd.Name].(*types.Func); ok {
				p.decls[fn] = goDecl{fd: fd, file: f}
			}
		}
	}
	return p
}

// standIns hands out empty packages for imports outside the module.
type standIns map[string]*types.Package

func (s standIns) Import(importPath string) (*types.Package, error) {
	if importPath == "unsafe" {
		return types.Unsafe, nil
	}
	if p := s[importPath]; p != nil {
		return p, nil
	}
	name := path.Base(importPath)
	if strings.HasPrefix(name, "v") && len(name) > 1 && name[1] >= '0' && name[1] <= '9' {
		name = path.Base(path.Dir(importPath)) // gopkg.in/x/v2
	}
	p := types.NewPackage(importPath, strings.TrimPrefix(name, "go-"))
	p.MarkComplete()
	s[importPath] = p
	return p, nil
}

// singleGoView type-checks one file on its own, which still resolves calls
// between its own functions and methods.
func singleGoView(fset *token.FileSet, rel string, src []byte, file *ast.File, err error) (*goView, *goSrcFile) {
	unit := &goSrcFile{rel: rel, src: src, file: file, err: err}
	p := checkGoPackage(fset, file.Name.Name, []*goSrcFile{unit}, standIns{})
	v := &goView{fset: fset, entry: p, pkgs: map[*types.Package]*goPkg{}}
	if p.types != nil {
		v.pkgs[p.types] = p
	}
	return v, unit
}

// ---------------- workspace loading ----------------

// goLoader loads the packages of one Go module from the workspace. It is
// used under the engine's project lock and discarded when the workspace
// changes.
type goLoader struct {
	ws       *workspace.Workspace
	fset     *token.FileSet
	modDir   string // workspace-relative directory of go.mod ("" for the root)
	modPath  string // module path; "" when there is no go.mod
	ctx      build.Context
	pkgs     map[string]*goPkg // by directory, entry packages by directory+"#"+name
	loading  map[string]bool
	stand    standIns
	files    int
	bytes    int64
	overflow bool
}

func newGoLoader(ws *workspace.Workspace, rel string) *goLoader {
	l := &goLoader{
		ws:      ws,
		fset:    token.NewFileSet(),
		pkgs:    make(map[string]*goPkg),
		loading: make(map[string]bool),
		stand:   standIns{},
	}
	for dir := path.Dir(rel); ; dir = path.Dir(dir) {
		if dir == "." {
			dir = ""
		}
		if b, err := ws.Read(path.Join(dir, "go.mod")); err == nil {
			l.modDir, l.modPath = dir, goModulePath(b)
			break
		}
		if dir == "" {
			break
		}
	}
	return l
}

func goModulePath(gomod []byte) string {
	for _, line := range strings.Split(string(gomod), "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "module" {
			return strings.Trim(f[1], `"`)
		}
	}
	return ""
}

// goContexts are the platforms tried for a file whose build constraints
// exclude the host (cmd/vibede-web is js/wasm only).
var goContexts = [][2]string{
	{"linux", "amd64"}, {"js", "wasm"}, {"windows", "amd64"}, {"darwin", "arm64"},
	{"linux", "arm64"}, {"wasip1", "wasm"}, {"freebsd", "amd64"},
}

// entry loads the package of rel under a build context that includes rel.
func (l *goLoader) entry(rel string) *goPkg {
	dir := path.Dir(rel)
	if dir == "." {
		dir = ""
	}
	abs, err := l.ws.Resolve(dir)
	if err != nil {
		return nil
	}
	l.ctx = build.Default
	for _, c := range append([][2]string{{build.Default.GOOS, build.Default.GOARCH}}, goContexts...) {
		ctx := build.Default
		ctx.GOOS, ctx.GOARCH = c[0], c[1]
		if ok, err := ctx.MatchFile(abs, path.Base(rel)); err == nil && ok {
			l.ctx = ctx
			break
		}
	}
	src, err := l.ws.Read(rel)
	if err != nil {
		return nil
	}
	head, err := parser.ParseFile(token.NewFileSet(), rel, src, parser.PackageClauseOnly)
	if err != nil || head.Name == nil {
		return nil
	}
	return l.load(dir, l.importPath(dir), head.Name.Name, strings.HasSuffix(rel, "_test.go"))
}

func (l *goLoader) importPath(dir string) string {
	if l.modPath == "" {
		return dir
	}
	rest := strings.TrimPrefix(strings.TrimPrefix(dir, l.modDir), "/")
	if rest == "" {
		return l.modPath
	}
	return l.modPath + "/" + rest
}

// Import loads module packages from source and stands in for the rest.
func (l *goLoader) Import(importPath string) (*types.Package, error) {
	if l.modPath != "" && (importPath == l.modPath || strings.HasPrefix(importPath, l.modPath+"/")) {
		dir := path.Join(l.modDir, strings.TrimPrefix(importPath, l.modPath))
		dir = strings.TrimPrefix(dir, "/")
		if p := l.load(dir, importPath, "", false); p != nil && p.types != nil {
			return p.types, nil
		}
	}
	return l.stand.Import(importPath)
}

// load parses and checks the package in dir. name selects a package clause
// (empty: the first non-test one); tests adds the _test.go files.
func (l *goLoader) load(dir, importPath, name string, tests bool) *goPkg {
	key := l.ctx.GOOS + "/" + l.ctx.GOARCH + ":" + dir + "#" + name
	if tests {
		key += "#test"
	}
	if p, ok := l.pkgs[key]; ok {
		return p
	}
	if l.loading[key] || l.overflow {
		return nil // an import cycle, or past the size bounds
	}
	l.loading[key] = true
	defer delete(l.loading, key)
	abs, err := l.ws.Resolve(dir)
	if err != nil {
		return nil
	}
	entries, err := l.ws.List(dir)
	if err != nil {
		return nil
	}
	var files []*goSrcFile
	for _, en := range entries {
		base := path.Base(en.Path)
		if en.IsDir || !strings.HasSuffix(base, ".go") || (!tests && strings.HasSuffix(base, "_test.go")) {
			continue
		}
		if ok, err := l.ctx.MatchFile(abs, base); err != nil || !ok {
			continue
		}
		if l.files >= maxProjectFiles || l.bytes+en.Size > maxProjectBytes {
			l.overflow = true
			break
		}
		src, err := l.ws.Read(en.Path)
		if err != nil {
			continue
		}
		f, perr := parser.ParseFile(l.fset, en.Path, src, parser.ParseComments|parser.AllErrors)
		if f == nil || f.Name == nil {
			continue
		}
		if name == "" && !strings.HasSuffix(f.Name.Name, "_test") {
			name = f.Name.Name
		}
		if f.Name.Name != name {
			continue
		}
		l.files++
		l.bytes += int64(len(src))
		files = append(files, &goSrcFile{rel: en.Path, src: src, file: f, err: perr})
	}
	if len(files) == 0 {
		l.pkgs[key] = nil
		return nil
	}
	sort.Slice(files, func(i, j int) bool { return files[i].rel < files[j].rel })
	p := checkGoPackage(l.fset, importPath, files, l)
	l.pkgs[key] = p
	return p
}

// view snapshots the loaded packages for one analysis.
func (l *goLoader) view(entry *goPkg) *goView {
	v := &goView{fset: l.fset, entry: entry, pkgs: make(map[*types.Package]*goPkg, len(l.pkgs))}
	for _, p := range l.pkgs {
		if p != nil && p.types != nil {
			v.pkgs[p.types] = p
		}
	}
	return v
}

// ---------------- one analysis request ----------------

// goSession holds one engine (memo) per file for one analysis request.
type goSession struct {
	view    *goView
	engines map[*goSrcFile]*goBigO
}

func (s *goSession) engine(f *goSrcFile) *goBigO {
	if g := s.engines[f]; g != nil {
		return g
	}
	free := make(map[string]*ast.FuncDecl)
	for _, d := range f.file.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil {
			if _, dup := free[fd.Name.Name]; !dup {
				free[fd.Name.Name] = fd
			}
		}
	}
	consts := collectGoConsts(f.file)
	if f.pkg != nil {
		consts = f.pkg.consts
	}
	info := &types.Info{}
	if f.pkg != nil {
		info = f.pkg.info
	}
	g := &goBigO{
		fset:     s.view.fset,
		src:      f.src,
		free:     free,
		memo:     make(map[string]BigOResult),
		visiting: make(map[string]bool),
		consts:   consts,
		handoff:  make(map[*ast.ForStmt]bool),
		sess:     s,
		unit:     f,
		info:     info,
	}
	s.engines[f] = g
	return g
}

// resolveCall returns the declaration a call runs when go/types resolved it
// to a function of a loaded package.
func (g *goBigO) resolveCall(call *ast.CallExpr) (goDecl, bool) {
	if g.sess == nil || g.info == nil {
		return goDecl{}, false
	}
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		return g.sess.view.decl(g.info.Uses[fun])
	case *ast.SelectorExpr:
		if sel, ok := g.info.Selections[fun]; ok {
			if sel.Kind() == types.FieldVal {
				return goDecl{}, false // a func-typed field
			}
			return g.sess.view.decl(sel.Obj())
		}
		return g.sess.view.decl(g.info.Uses[fun.Sel])
	case *ast.IndexExpr: // generic instantiation f[T](...)
		if id, ok := fun.X.(*ast.Ident); ok {
			return g.sess.view.decl(g.info.Uses[id])
		}
	}
	return goDecl{}, false
}

// callDecl is the cost of running d for call: the callee's own Big-O, except
// for calls whose input is fixed at the call site.
func (g *goBigO) callDecl(d goDecl, call *ast.CallExpr) (Complexity, []string) {
	if (d.fd.Recv == nil && constantCallArgs(call.Args)) || varargDrivenCall(d.fd, call) {
		return O1(), nil
	}
	r := g.sess.engine(d.file).analyze(d.fd)
	if r.C.IsConstant() {
		return r.C, nil
	}
	name := d.fd.Name.Name
	if d.fd.Recv != nil {
		name = receiverBase(d.fd) + "." + name
	}
	if d.file == g.unit {
		if d.fd.Recv == nil {
			return r.C, []string{fmt.Sprintf("calls %s() → %s", name, r.C)}
		}
		return r.C, []string{fmt.Sprintf("calls %s() at line %d → %s", name, g.line(call), r.C)}
	}
	return r.C, []string{fmt.Sprintf("calls %s() [%s:%d] at line %d → %s",
		name, d.file.rel, g.fset.Position(d.fd.Pos()).Line, g.line(call), r.C)}
}
