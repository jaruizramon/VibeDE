package analyze

import (
	"go/ast"
	"go/token"
	"strings"
)

// The Go side of generic_amortize.go: an inner loop over the enclosing
// iteration's own part of the data costs O(1) per outer step, because over
// all outer iterations the parts add up to one pass.
//
//	for c := range cells { for k := start[c]; k < start[c+1]; k++ { … } }
//	for len(q) > 0 { u := q[0]; q = q[1:]; for _, v := range adj[u] { … } }
//	for _, r := range rows { for _, x := range r.cells { … } }

// goLoopScope is what one enclosing loop's body sees change per iteration.
type goLoopScope struct {
	owners   map[string]bool // range/loop variables and values computed from them
	counters map[string]bool // variables the body steps or reslices
}

// goScopeOf collects the per-iteration names of a loop body. base are the
// loop's own variables.
func goScopeOf(base []string, body *ast.BlockStmt) goLoopScope {
	s := goLoopScope{owners: map[string]bool{}, counters: map[string]bool{}}
	for _, b := range base {
		if b != "" && b != "_" {
			s.owners[b] = true
		}
	}
	if body == nil {
		return s
	}
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.IncDecStmt:
			if id, ok := x.X.(*ast.Ident); ok {
				s.counters[id.Name] = true
			}
		case *ast.AssignStmt:
			for i, lhs := range x.Lhs {
				id, ok := lhs.(*ast.Ident)
				if !ok {
					continue
				}
				if x.Tok != token.ASSIGN && x.Tok != token.DEFINE {
					s.counters[id.Name] = true // `top -= 1`
					continue
				}
				// `q = q[1:]`, `st = st[:len(st)-1]`: a worklist consumed per step.
				if i < len(x.Rhs) {
					if se, ok := x.Rhs[i].(*ast.SliceExpr); ok {
						if base, ok := se.X.(*ast.Ident); ok && base.Name == id.Name {
							s.counters[id.Name] = true
						}
					}
				}
			}
		}
		return true
	})
	for changed := true; changed; {
		changed = false
		ast.Inspect(body, func(n ast.Node) bool {
			if _, ok := n.(*ast.FuncLit); ok {
				return false
			}
			as, ok := n.(*ast.AssignStmt)
			if !ok || (as.Tok != token.ASSIGN && as.Tok != token.DEFINE) {
				return true
			}
			for i, lhs := range as.Lhs {
				id, ok := lhs.(*ast.Ident)
				if !ok || id.Name == "_" || s.owners[id.Name] {
					continue
				}
				rhs := as.Rhs[0]
				if len(as.Rhs) == len(as.Lhs) {
					rhs = as.Rhs[i]
				}
				// `out = append(out, v)` grows out; it is not a fresh value.
				if s.derives(rhs) && !goMentionsName(rhs, id.Name) {
					s.owners[id.Name] = true
					changed = true
				}
			}
			return true
		})
	}
	return s
}

// derives reports a value computed per iteration: it uses an owner, indexes
// with a counter, reads the head of a consumed worklist (`q[0]`), or pops one
// (`heap.Pop(h)`, `<-ch`). A suffix slice (`v[i:]`) overlaps the next
// iteration's and does not count.
func (s goLoopScope) derives(e ast.Expr) bool {
	found, overlaps := false, false
	ast.Inspect(e, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.SliceExpr:
			if _, ok := s.part(x); !ok && (x.Low != nil || x.High != nil) {
				overlaps = true
			}
		case *ast.IndexExpr:
			if id, ok := x.X.(*ast.Ident); ok && s.counters[id.Name] {
				found = true // the head of a consumed worklist
			}
			if s.mentions(x.Index, true) {
				found = true
			}
		case *ast.UnaryExpr:
			if x.Op == token.ARROW {
				found = true
			}
		case *ast.CallExpr:
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok && popMethods[strings.ToLower(sel.Sel.Name)] {
				found = true
			}
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok && s.owners[id.Name] {
				found = true
			}
			return false // the selected field is not a variable
		case *ast.Ident:
			if s.owners[x.Name] {
				found = true
			}
		}
		return true
	})
	return found && !overlaps
}

// mentions reports an owner (or, when counters is set, a counter) in e.
func (s goLoopScope) mentions(e ast.Expr, counters bool) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && (s.owners[id.Name] || counters && s.counters[id.Name]) {
			found = true
		}
		return !found
	})
	return found
}

// lookup reports a bound that reads data through this scope's per-iteration
// names (`start[c]`, `node.lo`, `len(r.cells)`), and whether e is a plain
// constant instead. A bare variable (`i`, `n-1`) is neither.
func (s goLoopScope) lookup(e ast.Expr) (owned, constant bool) {
	if e == nil {
		return false, true
	}
	bare := false
	ast.Inspect(e, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.IndexExpr:
			if s.mentions(x.Index, true) {
				owned = true
			}
			if id, ok := x.X.(*ast.Ident); ok && s.owners[id.Name] {
				owned = true
			}
			return false
		case *ast.SelectorExpr:
			if root := goRootIdent(x); root != nil && s.owners[root.Name] {
				owned = true
			}
			return false
		case *ast.CallExpr:
			for _, a := range x.Args {
				o, c := s.lookup(a)
				owned = owned || o
				bare = bare || (!o && !c)
			}
			return false
		case *ast.Ident:
			if x.Name != "true" && x.Name != "false" && x.Name != "nil" {
				bare = true
			}
		}
		return true
	})
	return owned && !bare, !owned && !bare
}

func goRootIdent(e ast.Expr) *ast.Ident {
	for {
		switch x := e.(type) {
		case *ast.Ident:
			return x
		case *ast.SelectorExpr:
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.StarExpr:
			e = x.X
		case *ast.ParenExpr:
			e = x.X
		default:
			return nil
		}
	}
}

func goSizeLike(e ast.Expr) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			if id, ok := c.Fun.(*ast.Ident); ok && (id.Name == "len" || id.Name == "cap") {
				found = true
			}
		}
		return !found
	})
	return found
}

// boundsPart reports lo..hi walking a part: an offset pair read through the
// scope, or zero to the size of an owned value.
func (s goLoopScope) boundsPart(lo, hi ast.Expr) bool {
	lOwned, lConst := s.lookup(lo)
	hOwned, hConst := s.lookup(hi)
	switch {
	case lOwned && hOwned:
		return true
	case lConst && hOwned && goSizeLike(hi):
		return true
	case hConst && lOwned && goSizeLike(lo):
		return true
	}
	return false
}

// part reports whether a slice expression is one iteration's part: both
// bounds read through the scope (`nodes[start[c]:start[c+1]]`).
func (s goLoopScope) part(se *ast.SliceExpr) (bool, bool) {
	if se.Low == nil && se.High == nil {
		return false, true
	}
	ok := s.boundsPart(se.Low, se.High)
	return ok, ok
}

// iterates reports whether ranging over x walks this iteration's part.
func (s goLoopScope) iterates(x ast.Expr) bool {
	switch t := x.(type) {
	case *ast.ParenExpr:
		return s.iterates(t.X)
	case *ast.UnaryExpr:
		return s.iterates(t.X)
	case *ast.Ident:
		return s.owners[t.Name]
	case *ast.SelectorExpr:
		root := goRootIdent(t)
		return root != nil && s.owners[root.Name] || s.iterates(t.X)
	case *ast.IndexExpr:
		return s.mentions(t.Index, true) || s.iterates(t.X)
	case *ast.SliceExpr:
		ok, _ := s.part(t)
		return ok
	case *ast.CallExpr: // `g.Neighbors(u)`, `r.Cells()`
		if sel, ok := t.Fun.(*ast.SelectorExpr); ok {
			if s.iterates(sel.X) {
				return true
			}
			for _, a := range t.Args {
				if s.mentions(a, true) {
					return true
				}
			}
		}
	}
	return false
}

// amortizedLoop reports whether loop (a *ast.ForStmt or *ast.RangeStmt)
// walks the part of an enclosing loop's iteration.
func (g *goBigO) amortizedLoop(loop ast.Stmt) bool {
	for i := len(g.scopes) - 1; i >= 0; i-- {
		s := g.scopes[i]
		switch t := loop.(type) {
		case *ast.RangeStmt:
			if s.iterates(t.X) {
				return true
			}
		case *ast.ForStmt:
			as, ok := t.Init.(*ast.AssignStmt)
			be, ok2 := t.Cond.(*ast.BinaryExpr)
			if !ok || !ok2 || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
				continue
			}
			v, ok := as.Lhs[0].(*ast.Ident)
			if !ok {
				continue
			}
			bound := be.Y
			if id, ok := be.Y.(*ast.Ident); ok && id.Name == v.Name {
				bound = be.X
			}
			if s.boundsPart(as.Rhs[0], bound) {
				return true
			}
		}
	}
	return false
}

// loopScope builds the scope a loop's body sees.
func loopScope(loop ast.Stmt) goLoopScope {
	switch t := loop.(type) {
	case *ast.RangeStmt:
		var base []string
		for _, e := range []ast.Expr{t.Key, t.Value} {
			if id, ok := e.(*ast.Ident); ok {
				base = append(base, id.Name)
			}
		}
		return goScopeOf(base, t.Body)
	case *ast.ForStmt:
		s := goScopeOf([]string{goInitVar(t.Init)}, t.Body)
		if t.Post != nil {
			ast.Inspect(t.Post, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.IncDecStmt:
					if id, ok := x.X.(*ast.Ident); ok {
						s.counters[id.Name] = true
					}
				case *ast.AssignStmt:
					for _, l := range x.Lhs {
						if id, ok := l.(*ast.Ident); ok {
							s.counters[id.Name] = true
						}
					}
				}
				return true
			})
		}
		return s
	}
	return goLoopScope{}
}

func goMentionsName(e ast.Expr, name string) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == name {
			found = true
		}
		return !found
	})
	return found
}
