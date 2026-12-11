package analyze

import (
	"strings"
)

// Rust spells loops as iterator chains. A closure handed to an adapter such as
// `.any(|x| ...)` or `.retain(|x| ...)` runs once per element, so work inside
// it multiplies by the length of the iterated collection exactly like a `for`
// body does. Closures bound to a local (`let in_lot = |p| ...`) cost their body
// at every call site.

// rustCallbackFactor is the number of times a closure argument runs.
var rustCallbackFactor = map[string]Complexity{
	"any": ON(), "all": ON(), "find": ON(), "find_map": ON(), "position": ON(),
	"rposition": ON(), "fold": ON(), "try_fold": ON(), "reduce": ON(),
	"filter_map": ON(), "flat_map": ON(), "for_each": ON(), "try_for_each": ON(),
	"min_by": ON(), "max_by": ON(), "min_by_key": ON(), "max_by_key": ON(),
	"take_while": ON(), "skip_while": ON(), "map_while": ON(), "scan": ON(),
	"partition": ON(), "retain": ON(), "retain_mut": ON(), "dedup_by": ON(),
	"dedup_by_key": ON(),
	"sort_by":      ONLogN(), "sort_by_key": ONLogN(), "sort_unstable_by": ONLogN(),
	"sort_unstable_by_key": ONLogN(), "sort_by_cached_key": ONLogN(),
	"binary_search_by": OLogN(), "binary_search_by_key": OLogN(),
	"partition_point": OLogN(),
	// Option, Result and bool have these too; they loop only on an iterator.
	"map": ON(), "filter": ON(), "inspect": ON(),
}

// rustNeedsIterSource marks callback names shared with single-value types.
var rustNeedsIterSource = map[string]bool{"map": true, "filter": true, "inspect": true}

// rustIterSources are calls whose result is an iterator over a collection.
var rustIterSources = map[string]bool{
	"iter": true, "iter_mut": true, "into_iter": true, "chars": true, "bytes": true,
	"lines": true, "char_indices": true, "split_whitespace": true, "split": true,
	"rsplit": true, "splitn": true, "split_terminator": true, "windows": true,
	"chunks": true, "chunks_exact": true, "rchunks": true, "chunks_mut": true,
	"chunks_exact_mut": true, "drain": true, "values": true, "values_mut": true,
	"keys": true, "into_values": true, "into_keys": true, "par_iter": true,
	"par_iter_mut": true, "into_par_iter": true, "range": true, "matches": true,
	"match_indices": true,
}

// rustElemChanging adapters replace the element type, so a slice that was
// produced further up the chain is no longer what the closure receives.
var rustElemChanging = map[string]bool{
	"map": true, "filter_map": true, "flat_map": true, "scan": true, "zip": true,
	"flatten": true, "map_while": true, "unzip": true,
}

// rustChain is what the receiver expression of a method call reveals.
type rustChain struct {
	// keys say what the receiver is reached through: the leftmost identifier
	// of a plain path and the identifiers indexing into it (`lots[k].items`:
	// root `lots`, index `k`).
	keys dataKeys
	// source: an iterator-producing call, a range or an array feeds the chain.
	source bool
	// constant: the source has a compile-time size (array literal, literal
	// range, SCREAMING_CASE constant), so a closure over it runs O(1) times.
	constant bool
	// tree: the chain walks a children/next/left/right member.
	tree bool
	// overlap: the elements are `windows(k)` slices of a non-literal width,
	// which share items, so their sizes do not add up to one pass.
	overlap bool
}

func isScreamingConst(name string) bool {
	if len(name) < 2 {
		return false
	}
	letter := false
	for _, r := range name {
		switch {
		case r >= 'A' && r <= 'Z':
			letter = true
		case r >= '0' && r <= '9', r == '_':
		default:
			return false
		}
	}
	return letter
}

func (e *genericBigO) isCallHead(tok int) bool {
	t := e.s.toks[tok].text
	return isIdentText(t) && t != "in" && !genNonCallNames[t] && !genBlockKeywords[t]
}

// rustChainOf walks the receiver chain of the method-call name at token i back
// to its root. lo bounds the walk to the enclosing function body.
func (e *genericBigO) rustChainOf(i, lo int) rustChain {
	var c rustChain
	toks := e.s.toks
	elemKept := true
	p := i
	for p-2 >= lo && toks[p-1].text == "." {
		r := p - 2
		for r > lo && toks[r].text == "?" {
			r--
		}
		if toks[r].text == "]" {
			open := e.s.match[r]
			if open > lo && isIdentText(toks[open-1].text) {
				r = open - 1 // `xs[i].iter()`: the receiver is `xs`
			} else {
				c.source, c.constant = true, true // array literal
				return c
			}
		}
		if toks[r].text == ")" {
			open := e.s.match[r]
			if open < 0 || open > r {
				return c
			}
			if open-2 >= lo && e.isCallHead(open-1) && toks[open-2].text == "." {
				e.noteChainMethod(&c, open-1, &elemKept)
				p = open - 1
				continue
			}
			if open-1 >= lo && e.isCallHead(open-1) {
				return c // free or path call: the source is unknown
			}
			inner := toks[open+1 : r]
			for k, t := range inner {
				if t.text == ".." || t.text == "..=" {
					c.source = true
					c.constant = simpleInt(inner[:k]) && simpleInt(inner[k+1:])
					break
				}
			}
			return c
		}
		if isIdentText(toks[r].text) {
			e.walkPath(&c, r, lo)
		}
		return c
	}
	return c
}

func (e *genericBigO) walkPath(c *rustChain, r, lo int) {
	toks := e.s.toks
	if isScreamingConst(toks[r].text) {
		c.source, c.constant = true, true
	}
	var idx dataKeys
	for {
		if isTreeChildProp(toks[r].text) {
			c.tree = true
		}
		if r-2 >= lo && (toks[r-1].text == "." || toks[r-1].text == "::") {
			q := r - 2
			if toks[q].text == "]" {
				open := e.s.match[q]
				if open > lo && isIdentText(toks[open-1].text) {
					idx.add(indexKeys(toks[open+1:q], ""))
					r = open - 1
					continue
				}
				break
			}
			if isIdentText(toks[q].text) {
				r = q
				continue
			}
		}
		break
	}
	c.keys = dataKeys{roots: append([]string{toks[r].text}, idx.roots...), index: idx.index}
}

func (e *genericBigO) noteChainMethod(c *rustChain, n int, elemKept *bool) {
	name := strings.ToLower(e.s.toks[n].text)
	if rustIterSources[name] {
		c.source = true
	}
	if isTreeChildProp(name) {
		c.tree = true
	}
	if *elemKept && name == "windows" {
		if args := callArgs(e.s, n); len(args) != 1 || !simpleInt(args[0]) {
			c.overlap = true
		}
	}
	if rustElemChanging[name] {
		*elemKept = false
	}
}

// closureHead parses a closure's `|params|` (or `||`) starting at tok. It
// returns the parameter patterns and the first body token.
func (e *genericBigO) closureHead(tok, limit int) ([]pattern, int, bool) {
	toks := e.s.toks
	var pats []pattern
	body := tok + 1
	if toks[tok].text == "|" {
		end := -1
		for k := tok + 1; k <= limit && end < 0; k++ {
			switch toks[k].text {
			case "(", "[", "{":
				if m := e.s.match[k]; m > k {
					k = m
				}
			case "|":
				end = k
			}
		}
		if end < 0 {
			return nil, 0, false
		}
		at := tok + 1
		for _, part := range splitTopLevel(toks[tok+1:end], ",") {
			if len(part) > 0 {
				pats = append(pats, e.patternAt(at, at+len(part)-1))
			}
			at += len(part) + 1
		}
		body = end + 1
	}
	if body <= limit && toks[body].text == "->" { // `|x| -> T { ... }`
		for body <= limit && toks[body].text != "{" {
			body++
		}
	}
	if body > limit {
		return nil, 0, false
	}
	return pats, body, true
}

// patternNames flattens the names patterns bind.
func patternNames(pats []pattern) []string {
	var out []string
	for _, p := range pats {
		out = append(out, p.names...)
	}
	return out
}

// closureArg finds the closure among the call arguments between open and close
// and returns its parameters and first body token; the body ends at close-1.
func (e *genericBigO) closureArg(open, close int) ([]pattern, int, bool) {
	toks := e.s.toks
	for k := open + 1; k < close; k++ {
		switch toks[k].text {
		case "(", "[", "{":
			if m := e.s.match[k]; m > k {
				k = m
			}
		case "|", "||":
			return e.closureHead(k, close-1)
		}
	}
	return nil, 0, false
}

// userDefines reports whether the file defines a function or method called
// name, which then shadows the std adapter of the same name.
func (e *genericBigO) userDefines(name string) bool {
	if e.free[name] != nil {
		return true
	}
	for _, m := range e.methods {
		if m.name == name {
			return true
		}
	}
	return false
}

// rustCallbackLoop models `.adapter(|x| body)` at token i as a loop whose body
// is the closure.
func (e *genericBigO) rustCallbackLoop(i, lo, hi int) (braceLoop, bool) {
	toks := e.s.toks
	name := strings.ToLower(toks[i].text)
	factor, ok := rustCallbackFactor[name]
	if !ok || e.userDefines(toks[i].text) {
		return braceLoop{}, false
	}
	open := i + 1
	close := e.s.match[open]
	if close <= open || close > hi {
		return braceLoop{}, false
	}
	pats, body, ok := e.closureArg(open, close)
	if !ok {
		return braceLoop{}, false
	}
	ch := e.rustChainOf(i, lo)
	if rustNeedsIterSource[name] && !ch.source {
		return braceLoop{}, false
	}
	if ch.constant {
		return braceLoop{}, false
	}
	lp := braceLoop{
		line: toks[i].line, factor: factor, kind: "callback",
		bodyLo: body, bodyHi: close - 1, tree: ch.tree,
		owners: patternNames(pats), keys: ch.keys, overlap: ch.overlap,
		pats: pats, elemArgs: []int{0}, srcLo: -1, srcHi: -1,
		kw: "callback", hdrLo: -1, hdrHi: -1,
	}
	switch name {
	case "fold", "try_fold", "scan":
		lp.elemArgs = []int{1}
	case "sort_by", "sort_unstable_by", "min_by", "max_by", "dedup_by", "reduce":
		lp.elemArgs = []int{-1}
	}
	if i >= 2 {
		if start := e.chainStart(i-2, lo); start >= 0 {
			lp.srcLo, lp.srcHi = start, i-2
		}
	}
	return lp, true
}

// localClosures finds `let name = |params| body` bindings and returns the token
// range of each body.
func (e *genericBigO) localClosures(f *genericFunc) map[string]genRange {
	if e.fam != famRust || f.bodyLo < 0 {
		return nil
	}
	toks := e.s.toks
	hi := min(f.bodyHi, len(toks)-1)
	var out map[string]genRange
	for i := f.bodyLo; i+3 <= hi; i++ {
		if toks[i].text != "let" || e.insideNestedBrace(f, i) {
			continue
		}
		j := i + 1
		if toks[j].text == "mut" {
			j++
		}
		if j > hi || !isIdentText(toks[j].text) {
			continue
		}
		k := j + 1
		for k <= hi && toks[k].text != "=" && toks[k].text != ";" {
			switch toks[k].text {
			case "(", "[", "{":
				if m := e.s.match[k]; m > k {
					k = m
				}
			}
			k++
		}
		if k+1 > hi || toks[k].text != "=" {
			continue
		}
		m := k + 1
		if toks[m].text == "move" {
			m++
		}
		if m > hi || (toks[m].text != "|" && toks[m].text != "||") {
			continue
		}
		_, body, ok := e.closureHead(m, hi)
		if !ok {
			continue
		}
		end := body
		if toks[body].text == "{" {
			if end = e.s.match[body]; end < body {
				continue
			}
		} else {
			for end <= hi && toks[end].text != ";" {
				switch toks[end].text {
				case "(", "[", "{":
					if mm := e.s.match[end]; mm > end {
						end = mm
					}
				}
				end++
			}
			end--
		}
		if out == nil {
			out = make(map[string]genRange)
		}
		if _, dup := out[toks[j].text]; !dup {
			out[toks[j].text] = genRange{lo: body, hi: end}
		}
	}
	return out
}

// closureCost is the cost of one call of the local closure name: the loops and
// calls inside its body, without any loop that merely encloses the closure.
func (e *genericBigO) closureCost(f *genericFunc, loops []braceLoop, closures map[string]genRange, name string, seen map[string]bool) Complexity {
	if seen[name] {
		return O1()
	}
	seen[name] = true
	defer delete(seen, name)
	r := closures[name]
	inside := func(lp *braceLoop) bool { return lp.bodyLo >= r.lo && lp.bodyHi <= r.hi }
	best := O1()
	for a := range loops {
		if !inside(&loops[a]) {
			continue
		}
		var outer []*braceLoop
		for b := range loops {
			if a != b && inside(&loops[b]) &&
				loops[b].bodyLo <= loops[a].bodyLo && loops[a].bodyHi <= loops[b].bodyHi &&
				loops[b].bodyHi-loops[b].bodyLo > loops[a].bodyHi-loops[a].bodyLo {
				outer = append(outer, &loops[b])
			}
		}
		best = best.Max(loops[a].factor.Mul(factorChain(outer, loops[a].keys, loops[a].factor.NPow > 0)))
	}
	for _, cs := range callSitesInRange(e.s, r.lo, r.hi) {
		if e.insideNestedBrace(f, cs.tok) || e.isSelfCall(cs, f) {
			continue
		}
		var cost Complexity
		if _, ok := closures[cs.name]; ok && cs.sep == "" {
			cost = e.closureCost(f, loops, closures, cs.name, seen)
		} else {
			cost, _ = e.callCost(cs, f, e.siteLibraryCost)
		}
		best = best.Max(cost.Mul(e.callProduct(loops, cs.tok, f.bodyLo, &r, cost.NPow > 0)))
	}
	return best
}

// callProduct multiplies the factors of the loops around the call at tok.
// within limits it to loops inside a closure body; linear says whether the
// call's own cost grows at least linearly (see factorChain).
func (e *genericBigO) callProduct(loops []braceLoop, tok, lo int, within *genRange, linear bool) Complexity {
	var outer []*braceLoop
	for i := range loops {
		lp := &loops[i]
		if within != nil && (lp.bodyLo < within.lo || lp.bodyHi > within.hi) {
			continue
		}
		in := lp.bodyLo <= tok && tok <= lp.bodyHi
		for _, r := range lp.hdrPer {
			in = in || (r.lo <= tok && tok <= r.hi)
		}
		if in {
			outer = append(outer, lp)
		}
	}
	return factorChain(outer, e.rustChainOf(tok, lo).keys, linear)
}

// siteLibraryCost is libraryCallCost for a call inside f. Two Rust corrections:
// a scan whose receiver chain starts at a literal array, a literal range or a
// SCREAMING_CASE constant walks a fixed number of items, and `map`/`filter`/
// `inspect` off anything but an iterator chain is Option/Result/bool plumbing
// that runs its closure once.
func (e *genericBigO) siteLibraryCost(cs genCallSite, f *genericFunc) (Complexity, string) {
	cost, label := e.libraryCallCost(cs)
	if e.fam != famRust || cost.IsConstant() {
		return cost, label
	}
	ch := e.rustChainOf(cs.tok, f.bodyLo)
	if ch.constant || (rustNeedsIterSource[strings.ToLower(cs.name)] && !ch.source) {
		return O1(), ""
	}
	return cost, label
}

// rustForBinding records what `for pattern in expr {` binds per iteration.
func (e *genericBigO) rustForBinding(lp *braceLoop, hdrLo, hdrHi int) {
	toks := e.s.toks
	for k := hdrLo; k <= hdrHi; k++ {
		if toks[k].text != "in" {
			continue
		}
		if k-1 < hdrLo || k+1 > hdrHi {
			return
		}
		p := e.patternAt(hdrLo, k-1)
		if len(p.names) == 0 {
			return
		}
		lp.pats, lp.elemArgs = []pattern{p}, []int{0}
		lp.srcLo, lp.srcHi = k+1, hdrHi
		return
	}
}
