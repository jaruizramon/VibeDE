package analyze

import (
	"slices"
	"sort"
	"strings"
)

// A loop nested in another does not always multiply it. When the inner loop
// (or a call) works on data reached through a value that changes on every
// outer iteration, each outer iteration handles its own part of the data, and
// over all iterations the parts add up to one pass:
//
//	for c in 0..cells { for m in &nodes[start[c]..start[c + 1]] { … } }  // CSR offsets
//	while top > 0 { top -= 1; let node = &tree[stack[top]]; for b in &order[node.lo..node.hi] { … } }
//	while let Some(u) = q.pop_front() { for &v in &adj[u] { … } }        // BFS: O(V + E)
//	for r in &rows { for c in &r.cells { … } }                            // members of members
//
// Bounds built from the loop variable itself (`i..n`, `&v[i..]`) move with it
// and stay triangular; arbitrary looked-up values (`0..weights[i]`) are not
// sizes, so neither counts as a part.

// dataKeys say what some iterated or scanned data is reached through.
type dataKeys struct {
	roots []string // `node` in `node.start`, `r` in `r.cells`
	index []string // `c` in `start[c]`, `u` in `adj[u]`
}

func (k *dataKeys) add(o dataKeys) {
	k.roots = append(k.roots, o.roots...)
	k.index = append(k.index, o.index...)
}

// owns reports whether data reached through k is part of the loop's current
// iteration: rooted at a value bound per iteration, or indexed by one or by a
// counter the body steps. A counter never owns data rooted at it: `s += "x"`
// grows s, it does not hand out disjoint parts.
func (lp *braceLoop) owns(k dataKeys) bool {
	if lp.overlap {
		return false
	}
	for _, r := range k.roots {
		if slices.Contains(lp.owners, r) {
			return true
		}
	}
	for _, x := range k.index {
		if slices.Contains(lp.owners, x) || slices.Contains(lp.counters, x) {
			return true
		}
	}
	return false
}

// factorChain multiplies the factors of the loops around some work,
// innermost first. keys say what the work's own data is reached through and
// linear whether its cost grows at least linearly with that data. A loop that
// owns the work's data, or the data a linear loop between them iterates,
// contributes nothing: summed over its iterations the parts are one pass.
// Sublinear work (a binary search per part) keeps the factor, since
// Σ log|part| is not log of the total.
func factorChain(outer []*braceLoop, keys dataKeys, linear bool) Complexity {
	sort.SliceStable(outer, func(a, b int) bool {
		return outer[a].bodyHi-outer[a].bodyLo < outer[b].bodyHi-outer[b].bodyLo
	})
	c := O1()
	var pending []dataKeys
	if linear {
		pending = append(pending, keys)
	}
	for _, lp := range outer {
		owned := false
		for _, k := range pending {
			if lp.owns(k) {
				owned = true
				break
			}
		}
		if !owned {
			c = c.Mul(lp.factor)
		}
		if lp.factor.NPow > 0 {
			pending = append(pending, lp.keys)
		}
	}
	return c
}

// lookupKeys reads a loop bound such as `start[c]`, `node.start + node.count`
// or `row.len()`. ok is false when the bound uses a bare variable (`i`,
// `n - 1`), which makes the loop move with that variable rather than walk a
// part of some data.
func lookupKeys(ts []genToken) (dataKeys, bool) {
	var k dataKeys
	depth := 0
	for i, t := range ts {
		switch t.text {
		case "[":
			depth++
			continue
		case "]":
			depth--
			continue
		}
		if !isIdentText(t.text) {
			continue
		}
		prev, next := "", ""
		if i > 0 {
			prev = ts[i-1].text
		}
		if i+1 < len(ts) {
			next = ts[i+1].text
		}
		switch {
		case depth > 0:
			k.index = append(k.index, t.text)
		case prev == "." || prev == "::" || prev == "as" || t.text == "as":
			// a field, method or path segment, or a cast
		case next == "." || next == "[" || next == "?.":
			k.roots = append(k.roots, t.text)
		case next == "::" || next == "(":
			// a path prefix or a function call; its arguments are read too
		case isScreamingConst(t.text), isIntText(t.text), t.text == "true", t.text == "false":
		default:
			return dataKeys{}, false
		}
	}
	return k, true
}

// sizeLike reports a bound that is the size of something: `x.len()`,
// `x.count`, `len(x)`.
func sizeLike(ts []genToken) bool {
	for _, t := range ts {
		switch strings.ToLower(t.text) {
		case "len", "count", "size", "length":
			return true
		}
	}
	return false
}

func constBound(ts []genToken) bool {
	for _, t := range ts {
		if isIdentText(t.text) && !isIntText(t.text) && !isScreamingConst(t.text) {
			return false
		}
	}
	return true
}

// rangeKeys reads a range `a..b` that walks a part of some data: an offset
// pair (`start[c]..start[c + 1]`, `node.lo..node.hi`) or a member's size
// (`0..row.len()`).
func rangeKeys(a, b []genToken) (dataKeys, bool) {
	if len(b) > 0 && (b[0].text == "<" || b[0].text == "=") {
		b = b[1:] // Swift `..<`, Rust `..=` split by the lexer
	}
	ak, aok := lookupKeys(a)
	bk, bok := lookupKeys(b)
	if !aok || !bok {
		return dataKeys{}, false
	}
	switch {
	case len(ak.roots)+len(ak.index) > 0 && len(bk.roots)+len(bk.index) > 0:
		ak.add(bk)
		return ak, true
	case constBound(a) && sizeLike(b):
		return bk, true
	case constBound(b) && sizeLike(a):
		return ak, true
	}
	return dataKeys{}, false
}

// rangeOps split a range expression; rangeSplit finds the first at the top
// level of ts.
var rangeOps = map[string]bool{"..": true, "..=": true, "...": true, "until": true, "downTo": true}

func rangeSplit(ts []genToken, sep string) int {
	depth := 0
	for i, t := range ts {
		switch t.text {
		case "(", "[", "{":
			depth++
		case ")", "]", "}":
			depth--
		}
		if depth == 0 && (rangeOps[t.text] || (sep != "" && t.text == sep)) {
			return i
		}
	}
	return -1
}

// indexKeys reads the inside of `a[...]`: a single index contributes its
// identifiers, a slice only the keys of a part-shaped range.
func indexKeys(inner []genToken, slice string) dataKeys {
	if r := rangeSplit(inner, slice); r >= 0 {
		k, _ := rangeKeys(inner[:r], inner[r+1:])
		return k
	}
	var k dataKeys
	for _, t := range inner {
		if isIdentText(t.text) && !isScreamingConst(t.text) {
			k.index = append(k.index, t.text)
		}
	}
	return k
}

// iterKeys reads what a for-loop iterates: a range, or a collection
// expression whose root and indexes say where it lives. overlap reports
// `windows(k)` with a non-literal width.
func (e *genericBigO) iterKeys(lo, hi int) (dataKeys, bool) {
	toks := e.s.toks
	if lo < 0 || hi < lo || hi >= len(toks) {
		return dataKeys{}, false
	}
	ts := toks[lo : hi+1]
	if r := rangeSplit(ts, ""); r >= 0 {
		k, _ := rangeKeys(ts[:r], ts[r+1:])
		return k, false
	}
	var k dataKeys
	overlap := false
	i := lo
	for i <= hi && (toks[i].text == "&" || toks[i].text == "&&" || toks[i].text == "*" || toks[i].text == "mut") {
		i++
	}
	if i <= hi && isIdentText(toks[i].text) {
		k.roots = append(k.roots, toks[i].text)
	}
	slice := ""
	if e.fam == famPython {
		slice = ":"
	}
	for ; i <= hi; i++ {
		switch toks[i].text {
		case "[", "(":
			m := e.s.match[i]
			if m < i || m > hi {
				return k, overlap
			}
			switch {
			case toks[i].text == "[":
				k.add(indexKeys(toks[i+1:m], slice))
			case i >= 1 && toks[i-1].text == "windows":
				if args := callArgs(e.s, i-1); len(args) != 1 || !simpleInt(args[0]) {
					overlap = true
				}
			case i >= 2 && toks[i-2].text == "." && elementAccess[strings.ToLower(toks[i-1].text)]:
				k.add(indexKeys(toks[i+1:m], "")) // Java/Kotlin `adj.get(u)`
			}
			i = m
		}
	}
	return k, overlap
}

// elementAccess methods read one element, like indexing: `adj.get(u)`.
var elementAccess = map[string]bool{"get": true, "at": true, "elementat": true, "getordefault": true, "item": true}

// cStyleKeys reads `for (k = A; k < B; k++)`: a part when A and B form one
// (`start[c]` and `start[c + 1]`, or 0 and `x.length`).
func cStyleKeys(init, cond []genToken) dataKeys {
	eq := -1
	for i, t := range init {
		if t.text == "=" {
			eq = i
			break
		}
	}
	if eq < 1 {
		return dataKeys{}
	}
	v := ""
	for i := eq - 1; i >= 0; i-- {
		if isIdentText(init[i].text) {
			v = init[i].text
			break
		}
	}
	op := -1
	for i, t := range cond {
		switch t.text {
		case "<", "<=", ">", ">=", "!=":
			op = i
		}
		if op >= 0 {
			break
		}
	}
	if v == "" || op < 0 {
		return dataKeys{}
	}
	bound := cond[op+1:]
	for _, t := range bound {
		if t.text == v {
			bound = cond[:op]
			break
		}
	}
	k, _ := rangeKeys(init[eq+1:], bound)
	return k
}

// popMethods take the next item off a worklist.
var popMethods = map[string]bool{
	"pop": true, "pop_front": true, "pop_back": true, "popleft": true, "shift": true,
	"dequeue": true, "poll": true, "pollfirst": true, "polllast": true,
	"removefirst": true, "removelast": true, "next": true, "popfirst": true,
}

// perIter returns the names a loop body sees change on every iteration:
// base (its pattern), counters the body steps, and bindings computed from
// them or popped off a worklist.
func (e *genericBigO) perIter(base []string, lo, hi int) (owners, counters []string) {
	toks := e.s.toks
	owners = slices.Clone(base)
	if lo < 0 || hi < lo {
		return owners, nil
	}
	hi = min(hi, len(toks)-1)
	for k := lo; k <= hi; k++ {
		if !isIdentText(toks[k].text) {
			continue
		}
		stepped := k-1 >= lo && (toks[k-1].text == "++" || toks[k-1].text == "--")
		if k+1 <= hi {
			switch toks[k+1].text {
			case "+=", "-=", "*=", "/=", "%=", "<<=", ">>=", "|=", "&=", "^=", "++", "--":
				stepped = true
			}
		}
		if stepped && !slices.Contains(owners, toks[k].text) && !slices.Contains(counters, toks[k].text) {
			counters = append(counters, toks[k].text)
		}
	}
	for changed := true; changed; {
		changed = false
		for k := lo; k <= hi; k++ {
			names, rlo, rhi := e.bindingAt(k, lo, hi)
			if len(names) == 0 || !e.derived(rlo, rhi, owners, counters) || e.reads(rlo, rhi, names) {
				continue // `out = [...out, v]` grows out; it is not a fresh value
			}
			for _, n := range names {
				if n != "_" && !slices.Contains(owners, n) {
					owners = append(owners, n)
					changed = true
				}
			}
		}
	}
	return owners, counters
}

// bindingAt reads a binding statement at k: `let/var/val/const/auto pattern
// [: T] = rhs` or `name = rhs`. It returns the bound names and the rhs.
func (e *genericBigO) bindingAt(k, lo, hi int) ([]string, int, int) {
	toks := e.s.toks
	t := toks[k].text
	switch {
	case t == "let" || t == "var" || t == "val" || t == "const" || t == "auto":
		cond := k > lo && (toks[k-1].text == "if" || toks[k-1].text == "while")
		eq := -1
		for j := k + 1; j <= hi && j-k < 64; j++ {
			if toks[j].text == "=" {
				eq = j
				break
			}
			if toks[j].text == ";" || toks[j].text == "{" {
				break
			}
		}
		if eq < 0 || eq+1 > hi {
			return nil, 0, 0
		}
		names := bindingNames(toks[k+1 : eq])
		return names, eq + 1, e.stmtEnd(eq+1, hi, cond)
	case isIdentText(t) && k+2 <= hi && toks[k+1].text == "=":
		if k > lo {
			switch toks[k-1].text {
			case ".", "let", "var", "val", "const", "auto", "mut", ",", "(":
				return nil, 0, 0
			}
		}
		return []string{t}, k + 2, e.stmtEnd(k+2, hi, false)
	}
	return nil, 0, 0
}

// bindingNames lists the variables a binding pattern introduces: `x`,
// `(a, b)`, `Some(x)`, `[k, v]`, `mut x: T`.
func bindingNames(ts []genToken) []string {
	var out []string
	depth := 0
	for i, t := range ts {
		switch t.text {
		case "(", "[", "{", "<":
			depth++
			continue
		case ")", "]", "}", ">":
			depth--
			continue
		case ":":
			if depth == 0 {
				return out // the rest is a type annotation
			}
		}
		if !isIdentText(t.text) || isTypeName(t.text) && i+1 < len(ts) && ts[i+1].text == "(" {
			continue // `Some(` and other constructors
		}
		switch t.text {
		case "mut", "ref", "_", "const", "let", "var", "val", "final":
			continue
		}
		out = append(out, t.text)
	}
	return out
}

// derived reports whether rlo..rhi computes a per-iteration value: it uses a
// per-iteration name (a counter only as an index), or pops a worklist. A
// suffix slice such as `&v[i..]` overlaps the next iteration's and does not
// count.
func (e *genericBigO) derived(rlo, rhi int, owners, counters []string) bool {
	toks := e.s.toks
	if rlo < 0 || rhi < rlo {
		return false
	}
	slice := ""
	if e.fam == famPython {
		slice = ":"
	}
	found := false
	depth := 0
	for k := rlo; k <= rhi && k < len(toks); k++ {
		t := toks[k].text
		switch t {
		case "[":
			if m := e.s.match[k]; m > k && rangeSplit(toks[k+1:m], slice) >= 0 {
				if _, ok := rangeKeys(sliceSides(toks[k+1:m], slice)); !ok {
					return false
				}
			}
			depth++
			continue
		case "]":
			depth--
			continue
		}
		if k > rlo && (toks[k-1].text == "." || toks[k-1].text == "?.") {
			if popMethods[strings.ToLower(t)] {
				found = true
			}
			continue // a field or method name
		}
		if slices.Contains(owners, t) || (depth > 0 && slices.Contains(counters, t)) {
			found = true
		}
	}
	return found
}

// reads reports whether lo..hi uses one of names as a variable.
func (e *genericBigO) reads(lo, hi int, names []string) bool {
	for k := lo; k <= hi && k < len(e.s.toks); k++ {
		if slices.Contains(names, e.s.toks[k].text) && (k == lo || e.s.toks[k-1].text != ".") {
			return true
		}
	}
	return false
}

func sliceSides(inner []genToken, slice string) ([]genToken, []genToken) {
	r := rangeSplit(inner, slice)
	return inner[:r], inner[r+1:]
}

// partition fills a loop's per-iteration names and what it iterates.
func (e *genericBigO) partition(lp *braceLoop) {
	toks := e.s.toks
	base := lp.owners
	if lp.kw != "callback" && lp.hdrLo >= 0 && lp.hdrHi >= lp.hdrLo && lp.hdrHi < len(toks) {
		hdr := toks[lp.hdrLo : lp.hdrHi+1]
		switch lp.kw {
		case "for", "foreach":
			var semis []int
			for k, t := range hdr {
				if t.text == ";" {
					semis = append(semis, k)
				}
			}
			switch {
			case len(lp.pats) > 0: // Rust `for pattern in expr`
				base = patternNames(lp.pats)
				lp.keys, lp.overlap = e.iterKeys(lp.srcLo, lp.srcHi)
			case len(semis) >= 2: // C-style
				base = bindingNames(hdr[:semis[0]])
				if eq := slices.IndexFunc(hdr[:semis[0]], func(t genToken) bool { return t.text == "=" }); eq >= 0 {
					base = bindingNames(hdr[:eq])
				}
				lp.keys = cStyleKeys(hdr[:semis[0]], hdr[semis[0]+1:semis[1]])
			default: // for-each: `x of xs`, `x in xs`, `T x : xs`
				if sep := slices.IndexFunc(hdr, func(t genToken) bool {
					return t.text == "of" || t.text == "in" || t.text == ":"
				}); sep > 0 {
					base = bindingNames(hdr[:sep])
					if len(base) > 1 && !strings.ContainsAny(tokensText(hdr[:sep]), "([{") {
						base = base[len(base)-1:] // `final Foo x`: the last name
					}
					lp.keys, lp.overlap = e.iterKeys(lp.hdrLo+sep+1, lp.hdrHi)
				}
			}
		case "while":
			if hdr[0].text == "let" { // Rust `while let pattern = expr`
				if eq := slices.IndexFunc(hdr, func(t genToken) bool { return t.text == "=" }); eq > 1 {
					base = bindingNames(hdr[1:eq])
				}
			}
		}
	}
	lp.owners, lp.counters = e.perIter(base, lp.bodyLo, lp.bodyHi)
}

// arrowParams reads the parameters of a JS callback `x => …`, `(a, b) => …`
// or `function (a, b) { … }` starting at tok.
func (e *genericBigO) arrowParams(tok, hi int) []string {
	toks := e.s.toks
	if tok <= hi && toks[tok].text == "async" {
		tok++
	}
	if tok > hi {
		return nil
	}
	if toks[tok].text == "function" {
		for tok <= hi && toks[tok].text != "(" {
			tok++
		}
	}
	switch {
	case tok+1 <= hi && isIdentText(toks[tok].text) && toks[tok+1].text == "=>":
		return []string{toks[tok].text}
	case tok <= hi && toks[tok].text == "(":
		if m := e.s.match[tok]; m > tok && m <= hi {
			var out []string
			for _, part := range splitTopLevel(toks[tok+1:m], ",") {
				out = append(out, bindingNames(part)...)
			}
			return out
		}
	}
	return nil
}

// lambdaParams reads a Kotlin `{ a, b -> … }` or Swift `{ a, b in … }`
// trailing lambda whose body starts at lo; Kotlin's implicit parameter is
// `it`.
func (e *genericBigO) lambdaParams(lo, hi int) []string {
	toks := e.s.toks
	for k := lo; k <= hi && k-lo < 16; k++ {
		switch toks[k].text {
		case "->", "in":
			return bindingNames(toks[lo:k])
		case "{", ";", "=", "(":
			k = hi
		}
	}
	if e.lang == "kotlin" {
		return []string{"it"}
	}
	return nil
}
