package analyze

import (
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
)

// A call costs what its callee's own definition costs, wherever that
// definition lives. This file resolves call sites of the generic analyzers to
// definitions in the same file or in any other file of the workspace with the
// same language family, using the receiver's type when it can be worked out
// and the name alone when it is unambiguous.

// ---------------- parsed files ----------------

// genFile is one parsed source file. Parsing is its only writer: afterwards it
// is read-only, so a project shares one parse between concurrent analyses of
// the files that call into it.
type genFile struct {
	path    string
	lang    string
	fam     genFamily
	s       *genSource
	funcs   []*genericFunc
	types   []*TypeInfo
	impls   [][2]string // Rust `impl [Trait for] Type` blocks: {Type, Trait}
	imports []string
	notes   []string

	idx     funcIndex
	fields  map[string]map[string]string // type -> field -> declared type
	typeSet map[string]bool              // types defined or implemented here
	supers  map[string][]string          // type -> traits/base types declared here
	modules []string                     // names a qualified call uses for this file
}

// funcIndex finds functions by bare name, by `Type.name` and by method name.
type funcIndex struct {
	free    map[string][]*genericFunc
	methods map[string][]*genericFunc
	byName  map[string][]*genericFunc
}

func newFuncIndex() funcIndex {
	return funcIndex{
		free:    make(map[string][]*genericFunc),
		methods: make(map[string][]*genericFunc),
		byName:  make(map[string][]*genericFunc),
	}
}

func (x *funcIndex) add(f *genericFunc) {
	if f.name == "" {
		return
	}
	if f.recv == "" {
		x.free[f.name] = append(x.free[f.name], f)
		return
	}
	key := f.recv + "." + f.name
	x.methods[key] = append(x.methods[key], f)
	x.byName[f.name] = append(x.byName[f.name], f)
}

func (f *genFile) index() {
	f.idx = newFuncIndex()
	for _, fn := range f.funcs {
		fn.file = f
		f.idx.add(fn)
	}
	f.fields = make(map[string]map[string]string)
	f.typeSet = make(map[string]bool)
	f.supers = make(map[string][]string)
	for _, t := range f.types {
		if t.Name == "" {
			continue
		}
		f.typeSet[t.Name] = true
		for _, fl := range t.Fields {
			if fl.Name == "" || fl.Type == "" {
				continue
			}
			m := f.fields[t.Name]
			if m == nil {
				m = make(map[string]string)
				f.fields[t.Name] = m
			}
			if _, dup := m[fl.Name]; !dup {
				m[fl.Name] = fl.Type
			}
		}
		f.supers[t.Name] = joinUnique(f.supers[t.Name], t.Bases...)
		f.supers[t.Name] = joinUnique(f.supers[t.Name], t.Implements...)
	}
	for _, im := range f.impls {
		f.typeSet[im[0]] = true
		if im[1] != "" {
			f.supers[im[0]] = joinUnique(f.supers[im[0]], im[1])
		}
	}
	f.modules = moduleNames(f.path)
}

// moduleNames are the qualifiers that name a file in a call: `fire` for
// `bots/fire.rs` (`super::fire::f()`), `utils` for `utils.py`, and the
// directory for `mod.rs`, `index.ts` and `__init__.py`.
func moduleNames(p string) []string {
	base := path.Base(p)
	stem := strings.TrimSuffix(base, path.Ext(base))
	switch stem {
	case "mod", "index", "__init__":
		if dir := path.Base(path.Dir(p)); dir != "." && dir != "/" {
			return []string{dir}
		}
		return nil
	case "lib", "main":
		return nil
	}
	return []string{stem}
}

// ---------------- the project ----------------

// genProject indexes the parsed files of one language family in a workspace.
// It is immutable once built.
type genProject struct {
	files     []*genFile // sorted by path
	truncated bool
	idx       funcIndex
	fields    map[string][]*genFile // type -> files declaring its fields
	typeSet   map[string]bool
	supers    map[string][]string
}

func newGenProject(files []*genFile, truncated bool) *genProject {
	files = slices.Clone(files)
	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })
	p := &genProject{
		files:     files,
		truncated: truncated,
		idx:       newFuncIndex(),
		fields:    make(map[string][]*genFile),
		typeSet:   make(map[string]bool),
		supers:    make(map[string][]string),
	}
	for _, f := range files {
		for _, fn := range f.funcs {
			p.idx.add(fn)
		}
		for t := range f.fields {
			p.fields[t] = append(p.fields[t], f)
		}
		for t := range f.typeSet {
			p.typeSet[t] = true
		}
	}
	// Merge supertypes in path order so the lists do not depend on map order.
	for _, f := range files {
		names := make([]string, 0, len(f.supers))
		for t := range f.supers {
			names = append(names, t)
		}
		sort.Strings(names)
		for _, t := range names {
			p.supers[t] = joinUnique(p.supers[t], f.supers[t]...)
		}
	}
	return p
}

// ---------------- one analysis request ----------------

// genSession is one analysis request: the freshly parsed entry file, the
// project it may call into, and one engine (with its memo) per file reached.
// A new session per request keeps every result independent of which files
// were analyzed before.
type genSession struct {
	entry   *genFile
	proj    *genProject
	engines map[*genFile]*genericBigO
}

func newGenSession(entry *genFile, proj *genProject) *genSession {
	return &genSession{entry: entry, proj: proj, engines: make(map[*genFile]*genericBigO)}
}

func (s *genSession) engine(f *genFile) *genericBigO {
	e := s.engines[f]
	if e == nil {
		e = newGenericBigO(f, s)
		s.engines[f] = e
	}
	return e
}

// funcs returns what sel picks from the entry file and from the project. The
// project's shared parse of the entry path is replaced by the fresh entry.
func (s *genSession) funcs(sel func(*funcIndex) []*genericFunc) []*genericFunc {
	out := slices.Clone(sel(&s.entry.idx))
	if s.proj != nil {
		for _, f := range sel(&s.proj.idx) {
			if f.file.path != s.entry.path {
				out = append(out, f)
			}
		}
	}
	return out
}

func (s *genSession) isType(name string) bool {
	if name == "" {
		return false
	}
	return s.entry.typeSet[name] || (s.proj != nil && s.proj.typeSet[name])
}

func (s *genSession) supersOf(t string) []string {
	out := slices.Clone(s.entry.supers[t])
	if s.proj != nil {
		out = joinUnique(out, s.proj.supers[t]...)
	}
	return out
}

// fieldType is the declared type of field on type t, taken from the
// definition of t closest to from. Two equally close definitions that
// disagree leave it unknown.
func (s *genSession) fieldType(t, field string, from *genFile) string {
	var cands []*genFile
	if _, ok := s.entry.fields[t][field]; ok {
		cands = append(cands, s.entry)
	}
	if s.proj != nil {
		for _, f := range s.proj.fields[t] {
			if _, ok := f.fields[t][field]; ok && f.path != s.entry.path {
				cands = append(cands, f)
			}
		}
	}
	best, typ := -1, ""
	for _, f := range cands {
		p := pathProximity(from.path, f.path)
		ft := f.fields[t][field]
		switch {
		case p > best:
			best, typ = p, ft
		case p == best && ft != typ:
			typ = ""
		}
	}
	return typ
}

// pathProximity ranks how close two files are: the same file first, then by
// the number of leading directories they share.
func pathProximity(a, b string) int {
	if a == b {
		return 1 << 16
	}
	da, db := strings.Split(path.Dir(a), "/"), strings.Split(path.Dir(b), "/")
	n := 0
	for n < len(da) && n < len(db) && da[n] == db[n] {
		n++
	}
	return n
}

// ---------------- call resolution ----------------

// resolve returns the definitions a call site may run: usually one, or the
// overloads of one method that the call cannot tell apart. nil means the
// callee is outside the project or ambiguous; the caller then falls back to
// documented library costs.
func (e *genericBigO) resolve(cs genCallSite, from *genericFunc) []*genericFunc {
	name := cs.name
	if name == "" {
		return nil
	}
	one := func(f *genericFunc) []*genericFunc { return []*genericFunc{f} }
	free := func(x *funcIndex) []*genericFunc { return x.free[name] }
	switch cs.sep {
	case "":
		if e.isBound(name, cs.tok) {
			return nil // a closure or function value held in a variable
		}
		if f := e.free[name]; f != nil {
			return one(f)
		}
		if from != nil && from.recv != "" {
			if f := e.methods[from.recv+"."+name]; f != nil {
				return one(f)
			}
			// Implicit `this`: a class split over files (C# partial
			// classes, C++ out-of-line definitions).
			if e.fam == famJava || e.fam == famC {
				if t := e.methodOf(from.recv, cs); t != nil {
					return t
				}
			}
		}
		if e.fam != famRust {
			if _, label := e.libraryCallCost(cs); label != "" {
				return nil // a builtin such as Python sorted() or C strlen()
			}
		}
		return e.pick(e.sess.funcs(free), cs, true)
	case "::":
		switch cs.recv {
		case "Self":
			if from != nil && from.recv != "" {
				return e.methodOf(from.recv, cs)
			}
			return nil
		case "self", "super", "crate":
			return e.pick(e.sess.funcs(free), cs, true)
		}
		if e.sess.isType(cs.recv) {
			return e.methodOf(cs.recv, cs)
		}
		return e.moduleFree(cs, true)
	}
	switch cs.recv {
	case "self", "this":
		if from != nil && from.recv != "" {
			return e.methodOf(from.recv, cs)
		}
		return nil
	case "super":
		if f := e.uniqueMethod(name, from); f != nil {
			return one(f)
		}
		return nil
	}
	if t, ok := e.receiverType(cs); ok {
		if e.sess.isType(t) {
			return e.methodOf(t, cs)
		}
		return nil // a library type: its documented cost applies
	}
	if e.sess.isType(cs.recv) && !e.isBound(cs.recv, cs.tok) {
		return e.methodOf(cs.recv, cs) // static call: `Geometry.area(...)`
	}
	if t := e.moduleFree(cs, false); t != nil {
		return t
	}
	if e.commonName(cs) {
		return nil
	}
	return e.pick(e.sess.funcs(func(x *funcIndex) []*genericFunc { return x.byName[name] }), cs, true)
}

// methodOf finds method cs.name of type t, then of the traits and base types
// t declares (default and inherited methods).
func (e *genericBigO) methodOf(t string, cs genCallSite) []*genericFunc {
	byKey := func(key string) []*genericFunc {
		return e.sess.funcs(func(x *funcIndex) []*genericFunc { return x.methods[key] })
	}
	if c := e.pick(byKey(t+"."+cs.name), cs, false); len(c) > 0 {
		return c
	}
	for _, sup := range e.sess.supersOf(t) {
		if c := e.pick(byKey(sup+"."+cs.name), cs, false); len(c) > 0 {
			return c
		}
	}
	return nil
}

// moduleFree resolves `module::f()` / `module.f()` to a free function f of a
// file named like the qualifier. A `::` path may also name an inline module,
// so it falls back to the closest unique f.
func (e *genericBigO) moduleFree(cs genCallSite, path bool) []*genericFunc {
	all := e.sess.funcs(func(x *funcIndex) []*genericFunc { return x.free[cs.name] })
	var named []*genericFunc
	for _, f := range all {
		if slices.Contains(f.file.modules, cs.recv) {
			named = append(named, f)
		}
	}
	if len(named) > 0 {
		return e.pick(named, cs, true)
	}
	if path {
		return e.pick(all, cs, true)
	}
	return nil
}

// pick keeps the candidates closest to the calling file and, among several,
// those whose parameter count fits the call. unique asks for exactly one.
func (e *genericBigO) pick(cands []*genericFunc, cs genCallSite, unique bool) []*genericFunc {
	best := -1
	var out []*genericFunc
	for _, c := range cands {
		if !visibleFrom(e.file, c.file) {
			continue
		}
		switch p := pathProximity(e.file.path, c.file.path); {
		case p > best:
			best, out = p, []*genericFunc{c}
		case p == best:
			out = append(out, c)
		}
	}
	n := e.argCount(cs.tok)
	if len(out) > 1 {
		var fit []*genericFunc
		for _, c := range out {
			if len(sigParams(c)) == n {
				fit = append(fit, c)
			}
		}
		if len(fit) > 0 {
			out = fit
		}
	}
	if unique && (len(out) != 1 || len(sigParams(out[0])) != n) {
		return nil
	}
	return out
}

// argCount counts a call's arguments. String literals are masked out of the
// token stream, so `f("x")` is told from `f()` by the source bytes.
func (e *genericBigO) argCount(tok int) int {
	if n := len(callArgs(e.s, tok)); n > 0 {
		return n
	}
	if tok+1 >= len(e.s.toks) || e.s.toks[tok+1].text != "(" {
		return 0
	}
	open, close := tok+1, e.s.match[tok+1]
	if close <= open {
		return 0
	}
	if len(strings.TrimSpace(string(e.s.src[e.s.toks[open].pos+1:e.s.toks[close].pos]))) > 0 {
		return 1
	}
	return 0
}

// rustOwnCrate reports a Rust file that is a crate of its own: each file of
// an integration test, example or bench directory. Its functions are
// invisible to every other file.
func rustOwnCrate(f *genFile) bool {
	if f.fam != famRust {
		return false
	}
	for _, seg := range strings.Split(path.Dir(f.path), "/") {
		switch seg {
		case "tests", "examples", "benches":
			return true
		}
	}
	return false
}

// visibleFrom reports whether code in from can call a function of def.
func visibleFrom(from, def *genFile) bool {
	return from.path == def.path || !rustOwnCrate(def)
}

// isBound reports whether name is a variable at tok, which makes `name.f()`
// a method call even when a type shares the name (Python `list`, JS `map`).
func (e *genericBigO) isBound(name string, tok int) bool {
	for i := range e.loops {
		if lp := &e.loops[i]; tok >= lp.bodyLo && tok <= lp.bodyHi && lp.binds(name) {
			return true
		}
	}
	for _, b := range e.binds {
		if b.name == name && b.tok < tok {
			return true
		}
	}
	return false
}

// commonMethodNames are std and framework method names too generic to
// resolve by name alone: `x.get(k)` on an untyped receiver is far more likely
// a library container than the one project type that happens to define get.
var commonMethodNames = map[string]bool{
	"new": true, "default": true, "clone": true, "fmt": true, "eq": true, "ne": true,
	"cmp": true, "partial_cmp": true, "hash": true, "from": true, "into": true,
	"try_from": true, "try_into": true, "as_ref": true, "as_mut": true, "deref": true,
	"deref_mut": true, "drop": true, "next": true, "get": true, "get_mut": true,
	"set": true, "insert": true, "remove": true, "push": true, "pop": true, "len": true,
	"is_empty": true, "iter": true, "iter_mut": true, "into_iter": true, "map": true,
	"filter": true, "contains": true, "clear": true, "extend": true, "entry": true,
	"update": true, "add": true, "sub": true, "mul": true, "div": true, "neg": true,
	"index": true, "index_mut": true, "to_string": true, "to_owned": true,
	"borrow": true, "borrow_mut": true, "lock": true, "read": true, "write": true,
	"send": true, "recv": true, "spawn": true, "run": true, "min": true, "max": true,
	"abs": true, "sqrt": true, "unwrap": true, "expect": true, "and": true, "or": true,
	"then": true, "build": true, "finish": true, "flush": true, "close": true,
	"open": true, "start": true, "stop": true, "init": true, "load": true, "save": true,
	"apply": true, "call": true, "emit": true, "on": true, "off": true, "step": true,
	"tostring": true, "equals": true, "hashcode": true, "compareto": true,
	"valueof": true, "size": true, "put": true, "keys": true, "values": true,
	"foreach": true, "append": true, "join": true, "split": true, "replace": true,
	"trim": true, "parse": true, "format": true, "length": true, "count": true,
	"find": true, "sort": true, "reverse": true, "slice": true, "splice": true,
	"concat": true, "includes": true, "indexof": true, "has": true, "delete": true,
	"catch": true, "finally": true, "resolve": true, "reject": true, "bind": true,
	"dispose": true, "print": true, "println": true, "log": true, "debug": true,
	"info": true, "warn": true, "error": true, "render": true, "draw": true,
	"reset": true, "tick": true, "handle": true, "process": true, "execute": true,
	"commands": true, "entity": true, "with": true, "translation": true,
}

// commonName reports a method name to leave to library costs when the
// receiver's type is unknown.
func (e *genericBigO) commonName(cs genCallSite) bool {
	if commonMethodNames[strings.ToLower(cs.name)] {
		return true
	}
	_, label := e.libraryCallCost(cs)
	return label != ""
}

// callCost is the cost of one call site: the callee's own definition when
// the call resolves into the project, the documented library cost otherwise.
// lib supplies the library cost.
func (e *genericBigO) callCost(cs genCallSite, f *genericFunc, lib func(genCallSite, *genericFunc) (Complexity, string)) (Complexity, []string) {
	targets := e.resolve(cs, f)
	if len(targets) > 0 {
		// A call with only literal arguments and no receiver runs the
		// callee on a fixed input: `torus_mesh(0.5, 0.2)` is constant work
		// for its caller whatever the callee's loops scale with.
		if cs.sep != "." && cs.sep != "->" && literalArgs(callArgs(e.s, cs.tok)) {
			return O1(), nil
		}
		c := O1()
		var costliest *genericFunc
		for _, t := range targets {
			if t == f {
				continue
			}
			r := e.sess.engine(t.file).analyze(t)
			if costliest == nil || r.C.Max(c) != c {
				c, costliest = r.C.Max(c), t
			}
		}
		if costliest == nil || c.IsConstant() {
			return c, nil
		}
		return c, []string{e.callEvidence(cs, costliest, len(targets), c)}
	}
	cost, label := lib(cs, f)
	if label == "" {
		return cost, nil
	}
	return cost, []string{fmt.Sprintf("%s %s() at line %d → %s", label, cs.name, cs.line, cost)}
}

func (e *genericBigO) callEvidence(cs genCallSite, t *genericFunc, n int, c Complexity) string {
	if t.file == e.file && n == 1 {
		return fmt.Sprintf("calls %s() at line %d → %s", cs.name, cs.line, c)
	}
	name := t.name
	if t.recv != "" {
		name = t.recv + "." + t.name
	}
	where := fmt.Sprintf("%s:%d", t.file.path, t.fn.StartLine)
	if t.file == e.file {
		where = fmt.Sprintf("line %d", t.fn.StartLine)
	}
	if n > 1 {
		where += fmt.Sprintf(", costliest of %d definitions", n)
	}
	return fmt.Sprintf("calls %s() [%s] at line %d → %s", name, where, cs.line, c)
}

// literalArgs reports a non-empty argument list of literals only. String
// literals are masked out of the token stream and arrive as empty arguments.
func literalArgs(args [][]genToken) bool {
	if len(args) == 0 {
		return false
	}
	for _, a := range args {
		for _, t := range a {
			switch t.text {
			case "-", "+", "*", "/", "(", ")", "[", "]", ",", ".", "&",
				"true", "false", "None", "null", "nil", "undefined", "True", "False":
				continue
			}
			if t.text == "" || t.text[0] < '0' || t.text[0] > '9' {
				return false
			}
		}
	}
	return true
}

// ---------------- signatures ----------------

type sigParam struct {
	name string
	typ  string
}

// sigTokens splits signature or type text into identifiers, numbers and
// punctuation. String literals and Rust lifetimes are dropped.
func sigTokens(s string) []string {
	var out []string
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '"' || c == '`':
			j := i + 1
			for j < len(s) && s[j] != c {
				if s[j] == '\\' {
					j++
				}
				j++
			}
			i = j + 1
		case c == '\'':
			j := i + 1 // lifetime 'a, or a char literal in a default value
			for j < len(s) && isIdentByte(s[j]) {
				j++
			}
			if j < len(s) && s[j] == '\'' {
				j++
			}
			i = j
		case isIdentByte(c) || c == '$':
			j := i + 1
			for j < len(s) && (isIdentByte(s[j]) || s[j] == '$') {
				j++
			}
			out = append(out, s[i:j])
			i = j
		default:
			if i+1 < len(s) {
				switch s[i : i+2] {
				case "::", "->", "=>", "&&", "..", "?.":
					out = append(out, s[i:i+2])
					i += 2
					continue
				}
			}
			out = append(out, s[i:i+1])
			i++
		}
	}
	return out
}

// sigParamRange finds the parameter list of f's signature tokens: the index
// of the function name (or -1) and the open and close parentheses.
func sigParamRange(f *genericFunc, ts []string) (int, int, int) {
	name := -1
	for k, t := range ts {
		if t == f.name {
			name = k
			break
		}
	}
	angle := 0
	for k := name + 1; k < len(ts); k++ {
		switch ts[k] {
		case "<":
			angle++
		case ">":
			angle--
		case "(":
			if angle > 0 {
				continue
			}
			depth := 0
			for m := k; m < len(ts); m++ {
				switch ts[m] {
				case "(":
					depth++
				case ")":
					depth--
					if depth == 0 {
						return name, k, m
					}
				}
			}
			return name, k, len(ts)
		}
	}
	return name, -1, -1
}

var paramModifiers = map[string]bool{
	"mut": true, "ref": true, "final": true, "const": true, "out": true, "in": true,
	"params": true, "readonly": true, "public": true, "private": true, "protected": true,
	"val": true, "var": true, "inout": true, "volatile": true, "register": true,
	"struct": true, "unsigned": true, "signed": true, "dyn": true, "impl": true,
}

// sigParams lists f's parameters without the receiver (self, this, cls).
func sigParams(f *genericFunc) []sigParam {
	ts := sigTokens(f.fn.Signature)
	_, open, close := sigParamRange(f, ts)
	if open < 0 {
		return nil
	}
	var out []sigParam
	for _, seg := range splitTop(ts[open+1:close], ",") {
		if eq := indexTop(seg, "="); eq >= 0 {
			seg = seg[:eq]
		}
		for len(seg) > 0 && (seg[0] == "*" || seg[0] == "**" || seg[0] == "..." || seg[0] == "@") {
			if seg[0] == "@" && len(seg) > 1 {
				seg = seg[1:] // annotation name; its arguments stay in the type text
			}
			seg = seg[1:]
		}
		if len(seg) == 0 {
			continue
		}
		var name, typ string
		if colon := indexTop(seg, ":"); colon >= 0 {
			for k := colon - 1; k >= 0; k-- {
				if isIdentText(seg[k]) && !paramModifiers[seg[k]] {
					name = seg[k]
					break
				}
			}
			typ = strings.Join(seg[colon+1:], " ")
		} else {
			last := -1
			for k := len(seg) - 1; k >= 0; k-- {
				if isIdentText(strings.TrimPrefix(seg[k], "$")) {
					last = k
					break
				}
			}
			if last < 0 {
				continue
			}
			name = strings.TrimPrefix(seg[last], "$")
			var tt []string
			for _, t := range seg[:last] {
				if !paramModifiers[t] {
					tt = append(tt, t)
				}
			}
			typ = strings.Join(tt, " ")
		}
		switch name {
		case "", "self", "this", "cls":
			continue
		}
		out = append(out, sigParam{name: name, typ: typ})
	}
	return out
}

// sigReturn is f's declared return type: after `->` (Rust, Swift, Python) or
// `):` (TypeScript, Kotlin, PHP), or before the name in C-like declarations.
func sigReturn(f *genericFunc) string {
	ts := sigTokens(f.fn.Signature)
	name, _, close := sigParamRange(f, ts)
	if close < 0 {
		return ""
	}
	if close+1 < len(ts) && (ts[close+1] == "->" || ts[close+1] == ":") {
		var out []string
		depth := 0
		for _, t := range ts[close+2:] {
			switch t {
			case "<", "(", "[":
				depth++
			case ">", ")", "]":
				depth--
			case "where", "{", "=>", "=":
				if depth <= 0 {
					return strings.Join(out, " ")
				}
			}
			out = append(out, t)
		}
		return strings.Join(out, " ")
	}
	if name <= 0 || (f.file != nil && f.file.fam != famC && f.file.fam != famJava) {
		return ""
	}
	var out []string
	for _, t := range ts[:name] {
		switch t {
		case "public", "private", "protected", "static", "final", "abstract", "virtual",
			"override", "async", "inline", "constexpr", "extern", "synchronized",
			"native", "sealed", "internal", "unsafe", "new", "explicit", "func", "fun":
			continue
		}
		out = append(out, t)
	}
	return strings.Join(out, " ")
}

// splitTop splits ts at top-level occurrences of sep.
func splitTop(ts []string, sep string) [][]string {
	var out [][]string
	depth, start := 0, 0
	for k, t := range ts {
		switch t {
		case "(", "[", "{", "<":
			depth++
		case ")", "]", "}", ">":
			depth--
		}
		if t == sep && depth == 0 {
			out = append(out, ts[start:k])
			start = k + 1
		}
	}
	if start < len(ts) {
		out = append(out, ts[start:])
	}
	return out
}

func indexTop(ts []string, want string) int {
	depth := 0
	for k, t := range ts {
		switch t {
		case "(", "[", "{", "<":
			depth++
		case ")", "]", "}", ">":
			depth--
		}
		if t == want && depth == 0 {
			return k
		}
	}
	return -1
}

// ---------------- types ----------------

// tyExpr is a parsed type: a name with type arguments. Arrays and slices are
// named "[]" and tuples "()". Iterators are normalized to Iter<Item>.
type tyExpr struct {
	name string
	args []tyExpr
}

func (t tyExpr) arg(i int) (tyExpr, bool) {
	if i < len(t.args) {
		return t.args[i], true
	}
	return tyExpr{}, false
}

// derefWrappers dereference to their only type argument, so a method call on
// them reaches the inner type: `Box<Foo>`, Bevy `Res<Frame>`.
var derefWrappers = map[string]bool{
	"Box": true, "Rc": true, "Arc": true, "Ref": true, "RefMut": true, "MutexGuard": true,
	"RwLockReadGuard": true, "RwLockWriteGuard": true, "Cow": true, "Pin": true,
	"ManuallyDrop": true, "Res": true, "ResMut": true, "Local": true, "NonSend": true,
	"NonSendMut": true, "Mut": true, "Single": true, "Readonly": true, "Partial": true,
	"Required": true, "Promise": true, "Lazy": true, "Optional": true,
}

var seqTypes = map[string]bool{
	"vec": true, "vecdeque": true, "linkedlist": true, "hashset": true, "btreeset": true,
	"binaryheap": true, "indexset": true, "smallvec": true, "arrayvec": true, "list": true,
	"arraylist": true, "set": true, "mutablelist": true, "mutableset": true, "array": true,
	"collection": true, "iterable": true, "sequence": true, "ienumerable": true,
	"ilist": true, "icollection": true, "iset": true, "deque": true, "queue": true,
	"stack": true, "iter": true, "iterator": true, "intoiterator": true, "readonlyarray": true,
	"sortedset": true, "treeset": true, "[]": true,
}

var mapTypes = map[string]bool{
	"hashmap": true, "btreemap": true, "indexmap": true, "map": true, "dictionary": true,
	"mutablemap": true, "treemap": true, "idictionary": true, "record": true,
	"sortedmap": true, "linkedhashmap": true,
}

// parseTy parses type text. self replaces `Self`.
func parseTy(text, self string) (tyExpr, bool) {
	ts := sigTokens(text)
	if self != "" {
		for i, t := range ts {
			if t == "Self" {
				ts[i] = self
			}
		}
	}
	t, _, ok := parseTyAt(ts, 0)
	return t, ok
}

func parseTyAt(ts []string, i int) (tyExpr, int, bool) {
	for i < len(ts) {
		switch ts[i] {
		case "&", "&&", "*", "mut", "const", "dyn", "impl", "ref", "in", "out",
			"readonly", "final", "unsafe", "volatile", "struct", "class", "typename":
			i++
			continue
		}
		break
	}
	if i >= len(ts) {
		return tyExpr{}, i, false
	}
	var t tyExpr
	switch {
	case ts[i] == "(":
		t.name = "()"
		i++
		for i < len(ts) && ts[i] != ")" {
			el, j, ok := parseTyAt(ts, i)
			if !ok || j == i {
				return tyExpr{}, len(ts), false
			}
			t.args = append(t.args, el)
			i = j
			if i < len(ts) && ts[i] == "," {
				i++
			}
		}
		i++
	case ts[i] == "[":
		el, j, ok := parseTyAt(ts, i+1)
		if !ok {
			return tyExpr{}, len(ts), false
		}
		depth := 1
		for j < len(ts) && depth > 0 {
			switch ts[j] {
			case "[":
				depth++
			case "]":
				depth--
			}
			j++
		}
		t, i = tyExpr{name: "[]", args: []tyExpr{el}}, j
	case isIdentText(ts[i]):
		t.name = ts[i]
		i++
		for i+1 < len(ts) && (ts[i] == "::" || ts[i] == ".") && isIdentText(ts[i+1]) {
			t.name = ts[i+1]
			i += 2
		}
		if i < len(ts) && ts[i] == "<" {
			i++
			for i < len(ts) && ts[i] != ">" {
				if i+1 < len(ts) && isIdentText(ts[i]) && ts[i+1] == "=" {
					i += 2 // `Item = T`
				}
				arg, j, ok := parseTyAt(ts, i)
				if !ok || j == i {
					return tyExpr{}, len(ts), false
				}
				t.args = append(t.args, arg)
				i = j
				for i < len(ts) && ts[i] != "," && ts[i] != ">" {
					i++ // trait bounds and other trailing text
				}
				if i < len(ts) && ts[i] == "," {
					i++
				}
			}
			i++
		}
	default:
		return tyExpr{}, i, false
	}
	for i < len(ts) {
		switch {
		case ts[i] == "?" || ts[i] == "*" || ts[i] == "&":
			i++ // Kotlin/Swift/TS nullable, C/C++ pointer or reference
		case ts[i] == "[" && i+1 < len(ts) && ts[i+1] == "]":
			t = tyExpr{name: "[]", args: []tyExpr{t}}
			i += 2
		default:
			return normTy(t), i, true
		}
	}
	return normTy(t), i, true
}

func normTy(t tyExpr) tyExpr {
	for derefWrappers[t.name] && len(t.args) == 1 {
		t = t.args[0]
	}
	switch t.name {
	case "Iterator", "IntoIterator", "DoubleEndedIterator", "ExactSizeIterator":
		t.name = "Iter"
	}
	return t
}

// item is what iterating t yields: a sequence's element, a map's (key,
// value) pair, an Option's payload.
func (t tyExpr) item() (tyExpr, bool) {
	l := strings.ToLower(t.name)
	switch {
	case seqTypes[l]:
		if el, ok := t.arg(0); ok {
			if el.name == "[]" && l == "smallvec" {
				return el.arg(0)
			}
			return el, true
		}
	case mapTypes[l]:
		if len(t.args) == 2 {
			return tyExpr{name: "()", args: t.args}, true
		}
	case l == "option":
		return t.arg(0)
	}
	return tyExpr{}, false
}

// elem is what indexing t yields: a sequence's element or a map's value.
func (t tyExpr) elem() (tyExpr, bool) {
	if mapTypes[strings.ToLower(t.name)] {
		return t.arg(1)
	}
	return t.item()
}

// payload unwraps Option<T> and Result<T, E>.
func (t tyExpr) payload() (tyExpr, bool) {
	switch t.name {
	case "Option", "Result", "Some", "Ok":
		return t.arg(0)
	}
	return tyExpr{}, false
}

// ---------------- variable bindings ----------------

// varBind is one variable binding of the analyzed function: a parameter or a
// local with a declared type, or a local bound to an expression whose type is
// worked out when a call needs it.
type varBind struct {
	name   string
	tok    int    // the binding applies to uses after this token
	typ    string // declared type text; "" lets the expression decide
	lo, hi int    // the bound expression's tokens
	some   bool   // `Some(name) = expr`: the Option's payload
	elem   int    // >= 0: element elem of a tuple-typed expression
}

// pattern is one closure parameter or loop pattern: a name, or the names a
// tuple destructures ("_" keeps its position).
type pattern struct {
	names []string
	tuple bool
	typ   string // declared type of a closure parameter
}

// collectBinds lists f's parameters and local bindings in token order.
func (e *genericBigO) collectBinds(f *genericFunc) []varBind {
	var out []varBind
	for _, p := range sigParams(f) {
		if p.typ != "" {
			out = append(out, varBind{name: p.name, tok: -1, typ: p.typ, elem: -1})
		}
	}
	if f.bodyLo < 0 || f.bodyHi < f.bodyLo {
		return out
	}
	toks := e.s.toks
	hi := min(f.bodyHi, len(toks)-1)
	for i := f.bodyLo; i <= hi; i++ {
		if e.insideNestedBrace(f, i) {
			continue
		}
		switch t := toks[i].text; {
		case t == "let" || t == "var" || t == "val" || t == "const" || t == "auto":
			out = e.letBinds(out, i, f.bodyLo, hi)
		case f.python && isIdentText(t) && i+1 <= hi &&
			(i == f.bodyLo || toks[i-1].line < toks[i].line):
			out = e.pyBinds(out, i, hi)
		case (e.fam == famJava || e.fam == famC) && isIdentText(t) && e.sess.isType(t):
			out = e.declBind(out, i, hi)
		}
	}
	return out
}

// letBinds handles `let [mut] pattern [: T] = expr`, `if let Some(x) = expr`
// and the var/val/const/auto spellings of other languages.
func (e *genericBigO) letBinds(out []varBind, i, lo, hi int) []varBind {
	toks := e.s.toks
	cond := i > lo && (toks[i-1].text == "if" || toks[i-1].text == "while")
	j := i + 1
	if j <= hi && toks[j].text == "mut" {
		j++
	}
	if j > hi {
		return out
	}
	some := false
	var pat pattern
	switch {
	case toks[j].text == "Some" && j+1 <= hi && toks[j+1].text == "(":
		m := e.s.match[j+1]
		if m < 0 || m > hi {
			return out
		}
		p := e.patternAt(j+2, m-1)
		if p.tuple || len(p.names) != 1 {
			return out
		}
		pat, some, j = p, true, m+1
	case toks[j].text == "(":
		m := e.s.match[j]
		if m < 0 || m > hi {
			return out
		}
		pat, j = e.patternAt(j, m), m+1
	case isIdentText(toks[j].text):
		pat, j = pattern{names: []string{toks[j].text}}, j+1
	default:
		return out
	}
	typ := ""
	if j <= hi && toks[j].text == ":" {
		k := j + 1
		for k <= hi && toks[k].text != "=" && toks[k].text != ";" {
			if m := e.s.match[k]; m > k && (toks[k].text == "(" || toks[k].text == "[") {
				k = m
			}
			k++
		}
		typ, j = tokensText(toks[j+1:k]), k
	}
	if j > hi || toks[j].text != "=" {
		if typ != "" && !pat.tuple && !some {
			out = append(out, varBind{name: pat.names[0], tok: i, typ: typ, elem: -1})
		}
		return out
	}
	rlo := j + 1
	rhi := e.stmtEnd(rlo, hi, cond)
	if rhi < rlo {
		return out
	}
	if !pat.tuple {
		if typ != "" && !some {
			return append(out, varBind{name: pat.names[0], tok: i, typ: typ, elem: -1})
		}
		return append(out, varBind{name: pat.names[0], tok: i, lo: rlo, hi: rhi, some: some, elem: -1})
	}
	// `let (a, b) = (x, y)`: bind each name to its own expression.
	if toks[rlo].text == "(" && e.s.match[rlo] == rhi {
		parts := splitTopLevel(toks[rlo+1:rhi], ",")
		if len(parts) == len(pat.names) {
			at := rlo + 1
			for k, part := range parts {
				if pat.names[k] != "_" && len(part) > 0 {
					out = append(out, varBind{name: pat.names[k], tok: i, lo: at, hi: at + len(part) - 1, elem: -1})
				}
				at += len(part) + 1
			}
			return out
		}
	}
	for k, n := range pat.names {
		if n != "_" {
			out = append(out, varBind{name: n, tok: i, lo: rlo, hi: rhi, elem: k})
		}
	}
	return out
}

// stmtEnd is the last token of the expression starting at lo: up to `;`, a
// let-else `else`, or the block of an `if let`/`while let`.
func (e *genericBigO) stmtEnd(lo, hi int, cond bool) int {
	toks := e.s.toks
	for k := lo; k <= hi; k++ {
		switch toks[k].text {
		case ";", "else", "}":
			return k - 1
		case "{":
			if cond {
				return k - 1
			}
			if m := e.s.match[k]; m > k && m <= hi {
				k = m
			}
		case "(", "[":
			if m := e.s.match[k]; m > k && m <= hi {
				k = m
			}
		}
		if e.fam == famPython && k+1 <= hi && toks[k+1].line > toks[k].line {
			return k
		}
	}
	return hi
}

// pyBinds handles `name = expr` and `name: T = expr` at a Python statement
// start.
func (e *genericBigO) pyBinds(out []varBind, i, hi int) []varBind {
	toks := e.s.toks
	if i+1 > hi {
		return out
	}
	switch toks[i+1].text {
	case "=":
		if end := e.stmtEnd(i+2, hi, false); end >= i+2 {
			out = append(out, varBind{name: toks[i].text, tok: i, lo: i + 2, hi: end, elem: -1})
		}
	case ":":
		k := i + 2
		for k <= hi && toks[k].text != "=" && toks[k].line == toks[i].line {
			k++
		}
		if k > i+2 {
			out = append(out, varBind{name: toks[i].text, tok: i, typ: tokensText(toks[i+2 : k]), elem: -1})
		}
	}
	return out
}

// declBind handles C-like `Type name = ...;`, `Type<..> name;`, `Type* p`.
func (e *genericBigO) declBind(out []varBind, i, hi int) []varBind {
	toks := e.s.toks
	j := i + 1
	if j <= hi && toks[j].text == "<" {
		depth := 0
		for ; j <= hi; j++ {
			if toks[j].text == "<" {
				depth++
			} else if toks[j].text == ">" {
				depth--
				if depth == 0 {
					j++
					break
				}
			}
		}
	}
	for j <= hi && (toks[j].text == "*" || toks[j].text == "&" || toks[j].text == "?") {
		j++
	}
	if j+1 > hi || !isIdentText(toks[j].text) {
		return out
	}
	switch toks[j+1].text {
	case "=", ";", ",", ")":
		return append(out, varBind{name: toks[j].text, tok: j, typ: toks[i].text, elem: -1})
	}
	return out
}

// patternAt parses a binding pattern spanning lo..hi: `x`, `&x`, `mut x`,
// `(a, b)`, `&(a, _)`, optionally followed by `: Type`.
func (e *genericBigO) patternAt(lo, hi int) pattern {
	toks := e.s.toks
	for lo <= hi && (toks[lo].text == "&" || toks[lo].text == "&&" || toks[lo].text == "mut" || toks[lo].text == "ref") {
		lo++
	}
	if lo > hi {
		return pattern{}
	}
	var p pattern
	end := hi
	if toks[lo].text == "(" {
		m := e.s.match[lo]
		if m < 0 || m > hi {
			return pattern{}
		}
		p.tuple = true
		for _, part := range splitTopLevel(toks[lo+1:m], ",") {
			name := "_"
			for _, t := range part {
				if isIdentText(t.text) && t.text != "mut" && t.text != "ref" {
					name = t.text
					break
				}
				if t.text == "(" {
					break // nested tuple: keep the position only
				}
			}
			p.names = append(p.names, name)
		}
		end = m
	} else if isIdentText(toks[lo].text) {
		p.names, end = []string{toks[lo].text}, lo
	} else {
		return pattern{}
	}
	if end+1 <= hi && toks[end+1].text == ":" {
		p.typ = tokensText(toks[end+2 : hi+1])
	}
	return p
}

func (lp *braceLoop) binds(name string) bool {
	for _, p := range lp.pats {
		if slices.Contains(p.names, name) {
			return true
		}
	}
	return false
}

// ---------------- expression types ----------------

// libTy marks a value known to be of a library type whose methods are
// documented costs, not project definitions.
var libTy = tyExpr{name: "<library>"}

// mentionsProject reports whether t or one of its type arguments is a
// project type. Only such library values can hand out project values
// (`Vec<Pawn>`, Bevy `Query<&Body>`).
func (e *genericBigO) mentionsProject(t tyExpr) bool {
	if e.sess.isType(t.name) {
		return true
	}
	for _, a := range t.args {
		if e.mentionsProject(a) {
			return true
		}
	}
	return false
}

// stuck is the result of an expression whose evaluation stopped at a value
// of type cur: a library value stays a library value, anything else is
// unknown.
func (e *genericBigO) stuck(cur tyExpr) (tyExpr, bool) {
	if cur.name != "" && cur.name != "Option" && cur.name != "Result" && cur.name != "Iter" &&
		cur.name != "()" && cur.name != "[]" && !e.mentionsProject(cur) {
		return libTy, true
	}
	return tyExpr{}, false
}

// receiverType is the type a method call's receiver evaluates to. ok is
// false when it cannot be worked out.
func (e *genericBigO) receiverType(cs genCallSite) (string, bool) {
	end := cs.tok - 2
	if end < 0 || end < e.curLo() {
		return "", false
	}
	lo := e.chainStart(end, e.curLo())
	if lo < 0 {
		return "", false
	}
	t, ok := e.exprType(lo, end)
	if !ok || t.name == "" || t.name == "[]" || t.name == "()" {
		return "", false
	}
	return t.name, true
}

func (e *genericBigO) curLo() int {
	if e.cur == nil {
		return 0
	}
	return e.cur.bodyLo
}

// chainStart walks back from end over a postfix chain such as
// `cx.squads[k].list` or `m.pawn(id)?.body` and returns its first token.
func (e *genericBigO) chainStart(end, lo int) int {
	toks := e.s.toks
	i := end
	for i >= lo {
		for i >= lo {
			switch toks[i].text {
			case "?", "!":
				i--
				continue
			case "]":
				m := e.s.match[i]
				if m < lo || m > i {
					return -1
				}
				i = m - 1
				continue
			case ")":
				m := e.s.match[i]
				if m < lo || m > i {
					return -1
				}
				if n := e.turbofishName(m-1, lo); n >= 0 {
					i = n // `collect::<Vec<_>>()`
					break
				}
				qualified := m-2 >= lo && (toks[m-2].text == "." || toks[m-2].text == "::")
				if m-1 >= lo && isIdentText(toks[m-1].text) && (qualified || !genNonCallNames[toks[m-1].text]) {
					i = m - 1 // a call: continue from its name (`Foo::new()` included)
					break
				}
				return m // a parenthesized expression starts the chain
			}
			break
		}
		if i < lo || !isIdentText(toks[i].text) {
			return -1
		}
		if i-2 >= lo && (toks[i-1].text == "." || toks[i-1].text == "::" || toks[i-1].text == "->" || toks[i-1].text == "?.") {
			i -= 2
			continue
		}
		return i
	}
	return -1
}

// turbofishName returns the name token of `name::<T, U>` whose `>` is at
// gt, or -1.
func (e *genericBigO) turbofishName(gt, lo int) int {
	toks := e.s.toks
	if gt < lo || toks[gt].text != ">" && toks[gt].text != ">>" {
		return -1
	}
	depth := 0
	for k := gt; k >= lo; k-- {
		switch toks[k].text {
		case ">":
			depth++
		case ">>":
			depth += 2
		case "<":
			depth--
		case ";", "{", "}":
			return -1
		}
		if depth == 0 {
			if k-2 >= lo && toks[k-1].text == "::" && isIdentText(toks[k-2].text) {
				return k - 2
			}
			return -1
		}
	}
	return -1
}

// callOpen returns the `(` of a call whose name is at n, past any turbofish.
func (e *genericBigO) callOpen(n, hi int) int {
	toks := e.s.toks
	k := n + 1
	if k+1 <= hi && toks[k].text == "::" && toks[k+1].text == "<" {
		depth := 0
		for k++; k <= hi; k++ {
			switch toks[k].text {
			case "<":
				depth++
			case ">":
				depth--
			case ">>":
				depth -= 2
			}
			if depth <= 0 {
				k++
				break
			}
		}
	}
	if k <= hi && toks[k].text == "(" {
		return k
	}
	return -1
}

// exprType evaluates the type of the expression in lo..hi: a variable,
// `self`, a constructor, a call with a declared return type, and any chain
// of fields, indexing, `?` and method calls on them.
func (e *genericBigO) exprType(lo, hi int) (tyExpr, bool) {
	if e.typeDepth > 12 || lo > hi || lo < 0 || hi >= len(e.s.toks) {
		return tyExpr{}, false
	}
	e.typeDepth++
	defer func() { e.typeDepth-- }()
	toks := e.s.toks
	i := lo
	isNew := false
	for i <= hi {
		switch toks[i].text {
		case "&", "&&", "*", "mut", "await":
			i++
			continue
		case "new":
			isNew = true
			i++
			continue
		}
		break
	}
	if i > hi || !isIdentText(toks[i].text) {
		return tyExpr{}, false
	}
	var cur tyExpr
	start := i
	for i+2 <= hi && toks[i+1].text == "::" && isIdentText(toks[i+2].text) {
		i += 2
	}
	name := toks[i].text
	switch {
	case isNew:
		cur = tyExpr{name: name}
		i++
		if i <= hi && toks[i].text == "<" {
			for i <= hi && toks[i].text != "(" {
				i++
			}
		}
		if i <= hi && toks[i].text == "(" {
			i = e.s.match[i] + 1
		}
	case e.callOpen(i, hi) > 0:
		qual := ""
		if i > start {
			qual = toks[i-2].text
		}
		cs := genCallSite{name: name, recv: qual, tok: i, line: toks[i].line}
		if qual != "" {
			cs.sep = "::"
		}
		switch {
		case qual == "" && e.sess.isType(name):
			cur = tyExpr{name: name} // constructor: Python, Kotlin, Swift, tuple struct
		default:
			self := qual
			if qual == "Self" && e.cur != nil {
				self = e.cur.recv
			}
			targets := e.resolve(cs, e.cur)
			if t, ok := e.returnType(targets, self); ok {
				cur = t
			} else if e.sess.isType(self) && ctorName(name) {
				cur = tyExpr{name: self}
			} else if len(targets) == 0 && qual != "" && !e.sess.isType(qual) && isTypeName(qual) {
				return libTy, true // `BevySphere::new(..)`: a library constructor
			} else {
				return tyExpr{}, false
			}
		}
		if i = e.s.match[e.callOpen(i, hi)] + 1; i <= 0 {
			return tyExpr{}, false
		}
	case i+1 <= hi && toks[i+1].text == "{" && e.sess.isType(name):
		cur = tyExpr{name: name} // struct literal
		if i = e.s.match[i+1] + 1; i <= 0 {
			return tyExpr{}, false
		}
	case i > start:
		qual := toks[i-2].text
		if !e.sess.isType(qual) {
			return tyExpr{}, false
		}
		cur, i = tyExpr{name: qual}, i+1 // `Enum::Variant`
	case name == "self" || name == "this":
		if e.cur == nil || e.cur.recv == "" {
			return tyExpr{}, false
		}
		cur, i = tyExpr{name: e.cur.recv}, i+1
	default:
		t, ok := e.varType(name, start)
		if !ok {
			return tyExpr{}, false
		}
		cur, i = t, i+1
	}
	for i <= hi {
		switch t := toks[i].text; {
		case t == "?" || t == "!":
			if p, ok := cur.payload(); ok {
				cur = p
			}
			i++
		case t == "[":
			m := e.s.match[i]
			if m < i {
				return tyExpr{}, false
			}
			el, ok := cur.elem()
			if !ok {
				return e.stuck(cur)
			}
			cur, i = el, m+1
		case (t == "." || t == "?." || t == "->") && i+1 <= hi:
			n := toks[i+1].text
			if open := e.callOpen(i+1, hi); open > 0 {
				m := e.s.match[open]
				if m < 0 {
					return tyExpr{}, false
				}
				next, ok := e.methodResult(cur, genCallSite{name: n, sep: t, tok: i + 1, line: toks[i+1].line})
				if !ok {
					return e.stuck(cur)
				}
				cur, i = next, m+1
				continue
			}
			if isIntText(n) { // tuple field .0
				var idx int
				fmt.Sscanf(n, "%d", &idx)
				el, ok := cur.arg(idx)
				if !ok || cur.name != "()" {
					return tyExpr{}, false
				}
				cur, i = el, i+2
				continue
			}
			ft := e.sess.fieldType(cur.name, n, e.file)
			if ft == "" {
				return e.stuck(cur)
			}
			next, ok := parseTy(ft, cur.name)
			if !ok {
				return tyExpr{}, false
			}
			cur, i = next, i+2
		default:
			return tyExpr{}, false
		}
	}
	return cur, true
}

// ctorName reports associated functions that conventionally build Self.
func ctorName(name string) bool {
	for _, p := range []string{"new", "default", "with", "from", "build", "create", "open", "load", "parse"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// returnType is the declared return type shared by targets.
func (e *genericBigO) returnType(targets []*genericFunc, self string) (tyExpr, bool) {
	var out tyExpr
	for k, t := range targets {
		s := self
		if s == "" || !e.sess.isType(s) {
			s = t.recv
		}
		rt, ok := parseTy(sigReturn(t), s)
		if !ok {
			return tyExpr{}, false
		}
		if k > 0 && rt.name != out.name {
			return tyExpr{}, false
		}
		out = rt
	}
	return out, len(targets) > 0
}

// methodResult is the type a method call on a value of type cur returns:
// the declared return type of a project method, or the item/Option shape of
// the common std collection, Option and iterator methods.
func (e *genericBigO) methodResult(cur tyExpr, cs genCallSite) (tyExpr, bool) {
	if cur.name == libTy.name {
		return libTy, true
	}
	if e.sess.isType(cur.name) {
		return e.returnType(e.methodOf(cur.name, cs), cur.name)
	}
	opt := func(t tyExpr, ok bool) (tyExpr, bool) {
		if !ok {
			return tyExpr{}, false
		}
		return tyExpr{name: "Option", args: []tyExpr{t}}, true
	}
	iter := func(t tyExpr, ok bool) (tyExpr, bool) {
		if !ok {
			return tyExpr{}, false
		}
		return tyExpr{name: "Iter", args: []tyExpr{t}}, true
	}
	switch cs.name {
	case "clone", "cloned", "copied", "to_owned", "as_ref", "as_mut", "as_deref",
		"as_deref_mut", "by_ref", "deref", "deref_mut", "as_slice", "as_mut_slice",
		"filter", "rev", "skip", "take", "step_by", "peekable", "skip_while",
		"take_while", "inspect", "chain", "fuse", "cycle":
		return cur, true
	case "borrow", "borrow_mut":
		if cur.name == "RefCell" {
			return cur.arg(0)
		}
		return cur, true
	case "lock", "read", "write":
		if cur.name == "Mutex" || cur.name == "RwLock" {
			if in, ok := cur.arg(0); ok {
				return tyExpr{name: "Result", args: []tyExpr{in}}, true
			}
		}
	case "unwrap", "expect", "unwrap_or", "unwrap_or_default", "unwrap_or_else", "unwrap_unchecked":
		return cur.payload()
	case "get", "get_mut":
		return opt(cur.elem())
	case "first", "last", "first_mut", "last_mut", "pop", "pop_front", "pop_back",
		"front", "back", "front_mut", "back_mut", "peek", "find", "next", "next_back",
		"nth", "min_by", "max_by", "min_by_key", "max_by_key", "min", "max":
		if cur.name == "Option" {
			return cur, cs.name == "filter"
		}
		return opt(cur.item())
	case "iter", "iter_mut", "into_iter", "drain":
		if cur.name == "Iter" {
			return cur, true
		}
		return iter(cur.item())
	case "values", "values_mut", "into_values":
		return iter(cur.arg(1))
	case "keys", "into_keys":
		return iter(cur.arg(0))
	case "enumerate":
		if it, ok := cur.item(); ok && cur.name == "Iter" {
			return tyExpr{name: "Iter", args: []tyExpr{{name: "()", args: []tyExpr{{name: "usize"}, it}}}}, true
		}
	}
	return tyExpr{}, false
}

// varType is the type of variable name where it is used at tok: from the
// innermost loop or closure that binds it, else from the last binding
// before tok.
func (e *genericBigO) varType(name string, tok int) (tyExpr, bool) {
	var in *braceLoop
	for i := range e.loops {
		lp := &e.loops[i]
		if tok < lp.bodyLo || tok > lp.bodyHi || !lp.binds(name) {
			continue
		}
		if in == nil || lp.bodyHi-lp.bodyLo < in.bodyHi-in.bodyLo {
			in = lp
		}
	}
	if in != nil {
		return e.loopBindType(in, name)
	}
	for i := len(e.binds) - 1; i >= 0; i-- {
		b := e.binds[i]
		if b.name != name || b.tok >= tok {
			continue
		}
		self := ""
		if e.cur != nil {
			self = e.cur.recv
		}
		if b.typ != "" {
			return parseTy(b.typ, self)
		}
		t, ok := e.exprType(b.lo, b.hi)
		if !ok {
			return tyExpr{}, false
		}
		if b.some {
			if t, ok = t.payload(); !ok {
				return tyExpr{}, false
			}
		}
		if b.elem >= 0 {
			if t.name != "()" {
				return tyExpr{}, false
			}
			return t.arg(b.elem)
		}
		return t, true
	}
	return tyExpr{}, false
}

// loopBindType is the type a loop pattern or closure parameter gives name:
// its declared type, else the item of the iterated expression.
func (e *genericBigO) loopBindType(lp *braceLoop, name string) (tyExpr, bool) {
	for pi, p := range lp.pats {
		pos := slices.Index(p.names, name)
		if pos < 0 {
			continue
		}
		self := ""
		if e.cur != nil {
			self = e.cur.recv
		}
		var t tyExpr
		if p.typ != "" {
			pt, ok := parseTy(p.typ, self)
			if !ok {
				return tyExpr{}, false
			}
			t = pt
		} else {
			if !slices.Contains(lp.elemArgs, pi) && !slices.Contains(lp.elemArgs, -1) {
				return tyExpr{}, false
			}
			src, ok := e.exprType(lp.srcLo, lp.srcHi)
			if !ok {
				return tyExpr{}, false
			}
			if t, ok = src.item(); !ok {
				return tyExpr{}, false
			}
		}
		if !p.tuple {
			return t, true
		}
		if t.name != "()" {
			return tyExpr{}, false
		}
		return t.arg(pos)
	}
	return tyExpr{}, false
}

// isTypeName reports a name spelled like a type: `Vec`, `BevySphere`.
func isTypeName(name string) bool {
	return name != "" && name[0] >= 'A' && name[0] <= 'Z'
}
