package analyze

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// genericBigO computes static complexity estimates for token/indentation
// languages. Results are memoized per function and call-graph cycles degrade
// to O(1) so analysis always terminates.
type genRange struct {
	lo int
	hi int
}

type genericBigO struct {
	s    *genSource
	lang string
	fam  genFamily
	file *genFile
	sess *genSession
	// free and methods index this file's own functions (first definition
	// of a name wins), which is how same-file calls have always resolved.
	free     map[string]*genericFunc
	methods  map[string]*genericFunc
	memo     map[*genericFunc]BigOResult
	visiting map[*genericFunc]bool
	// varTypes maps a local variable to a container kind inferred from its
	// constructor or declaration for the function currently being analyzed.
	varTypes map[string]string
	// binds and loops describe the function being analyzed for receiver
	// type inference: its variable bindings and its loops/callbacks.
	binds     []varBind
	loops     []braceLoop
	cur       *genericFunc
	typeDepth int

	nestedLines map[*genericFunc][]genRange
	nestedToks  map[*genericFunc][]genRange
}

func newGenericBigO(file *genFile, sess *genSession) *genericBigO {
	s, funcs := file.s, file.funcs
	e := &genericBigO{
		s:        s,
		lang:     s.lang,
		fam:      file.fam,
		file:     file,
		sess:     sess,
		free:     make(map[string]*genericFunc),
		methods:  make(map[string]*genericFunc),
		memo:     make(map[*genericFunc]BigOResult),
		visiting: make(map[*genericFunc]bool),

		nestedLines: make(map[*genericFunc][]genRange, len(funcs)),
		nestedToks:  make(map[*genericFunc][]genRange, len(funcs)),
	}
	for _, f := range funcs {
		if f.name == "" {
			continue
		}
		if f.recv != "" {
			key := f.recv + "." + f.name
			if _, ok := e.methods[key]; !ok {
				e.methods[key] = f
			}
			continue
		}
		if _, ok := e.free[f.name]; !ok {
			e.free[f.name] = f
		}
	}
	// Precompute which functions are nested inside other functions so
	// per-token/per-line checks stay cheap.
	for _, f := range funcs {
		if f.bodyLo < 0 {
			continue
		}
		for _, g := range funcs {
			if g == f || g.bodyLo < 0 || g.python != f.python {
				continue
			}
			if f.python {
				if g.fn.StartLine > f.fn.StartLine && g.fn.EndLine <= f.fn.EndLine {
					e.nestedLines[f] = append(e.nestedLines[f],
						genRange{lo: g.fn.StartLine, hi: g.fn.EndLine})
				}
				continue
			}
			if g.bodyLo >= f.bodyLo && g.bodyHi <= f.bodyHi {
				lo := g.bodyLo - 1
				if lo < 0 {
					lo = 0
				}
				hi := g.bodyHi + 1
				if hi >= len(s.toks) {
					hi = len(s.toks) - 1
				}
				e.nestedToks[f] = append(e.nestedToks[f], genRange{lo: lo, hi: hi})
			}
		}
	}
	return e
}

func (e *genericBigO) analyze(f *genericFunc) BigOResult {
	if f == nil {
		return BigOResult{C: O1()}
	}
	if r, ok := e.memo[f]; ok {
		return r
	}
	if e.visiting[f] {
		return BigOResult{C: O1()}
	}
	e.visiting[f] = true
	defer delete(e.visiting, f)

	savedTypes, savedBinds, savedLoops, savedCur := e.varTypes, e.binds, e.loops, e.cur
	e.varTypes = inferVarTypes(e.s, f)
	e.cur, e.loops = f, nil
	e.binds = e.collectBinds(f)
	defer func() { e.varTypes, e.binds, e.loops, e.cur = savedTypes, savedBinds, savedLoops, savedCur }()

	var res BigOResult
	if f.python {
		res = e.pythonBase(f)
	} else {
		res = e.braceBase(f)
	}
	rec := e.recursion(f)
	if rec.Recursive {
		res.C = res.C.Max(rec.C)
		res.Evidence = append(res.Evidence, rec.Evidence...)
		res.Recursive = true
	}
	if res.C.IsConstant() && len(res.Evidence) == 0 {
		res.Evidence = []string{"no loops or recursion detected → O(1)"}
	}
	res.Evidence = capEvidence(res.Evidence, maxEvidence)
	res.Calls = e.callsOf(f)
	e.memo[f] = res
	return res
}

func (e *genericBigO) callsOf(f *genericFunc) []string {
	if f.bodyLo < 0 || f.bodyHi < f.bodyLo {
		return nil
	}
	sites := callSitesInRange(e.s, f.bodyLo, f.bodyHi)
	out := make([]string, 0, len(sites))
	for _, cs := range sites {
		if f.python {
			if e.pythonNestedLine(f, cs.line) {
				continue
			}
		} else if e.insideNestedBrace(f, cs.tok) {
			continue
		}
		out = append(out, cs.name)
	}
	return out
}

func (e *genericBigO) uniqueMethod(name string, from *genericFunc) *genericFunc {
	var found *genericFunc
	for _, f := range e.methods {
		if f.name != name || f == from {
			continue
		}
		if found != nil {
			return nil
		}
		found = f
	}
	return found
}

func (e *genericBigO) isSelfCall(cs genCallSite, f *genericFunc) bool {
	if f == nil || cs.name != f.name {
		return false
	}
	switch cs.recv {
	case "":
		if cs.sep != "" {
			return false // a method of some expression's result
		}
		if f.recv != "" {
			if free := e.free[cs.name]; free != nil && free != f {
				return false
			}
		}
		return true
	case "self", "this":
		return true
	case "Self":
		return f.recv != ""
	}
	return cs.recv == f.recv
}

// ---------------- call sites and library costs ----------------

type genCallSite struct {
	name string
	recv string // identifier right before the separator, if any
	// sep is ".", "::" or "->" for a qualified call and "" for a bare one.
	sep  string
	tok  int
	line int
}

func callSitesInRange(s *genSource, lo, hi int) []genCallSite {
	if lo < 0 {
		lo = 0
	}
	if hi >= len(s.toks) {
		hi = len(s.toks) - 1
	}
	var out []genCallSite
	for i := lo; i+1 <= hi && i+1 < len(s.toks); i++ {
		t := s.toks[i]
		if !isIdentText(t.text) {
			continue
		}
		if s.toks[i+1].text != "(" {
			continue
		}
		if i > 0 {
			switch s.toks[i-1].text {
			case "function", "fn", "def", "new", "class", "struct",
				"interface", "enum", "trait", "type":
				continue
			}
		}
		recv, sep := "", ""
		if i >= 1 {
			switch s.toks[i-1].text {
			case ".", "::", "->":
				sep = s.toks[i-1].text
				if i >= 2 && isIdentText(s.toks[i-2].text) {
					recv = s.toks[i-2].text
				}
			}
		}
		// Block keywords are not calls, but the same word is a method name
		// after a dot: JS `text.match(...)`, Swift `xs.firstIndex(...)`.
		if sep == "" && (genNonCallNames[t.text] || genBlockKeywords[t.text]) {
			continue
		}
		out = append(out, genCallSite{name: t.text, recv: recv, sep: sep, tok: i, line: t.line})
	}
	return out
}

// libraryCallCost returns the documented cost of a call for the analyzed
// language. The token index is needed for calls whose cost depends on the
// argument, e.g. Python list.insert(0, x).
func (e *genericBigO) libraryCallCost(cs genCallSite) (Complexity, string) {
	n := strings.ToLower(cs.name)
	args := callArgs(e.s, cs.tok)
	kind := ""
	if cs.recv != "" {
		kind = e.varTypes[strings.ToLower(cs.recv)]
	}
	switch {
	case kind != "" && (n == "count" || n == "size" || n == "length" || n == "len"):
		switch kind {
		case kindString:
			return ON(), "grapheme/character scan"
		default:
			return O1(), "container length"
		}
	case kind != "" && (n == "contains" || n == "has" || n == "includes" ||
		n == "indexof" || n == "find" || n == "exists" || n == "count"):
		switch kind {
		case kindSet, kindMap:
			return O1(), "hash lookup"
		case kindSortedSet, kindSortedMap:
			return OLogN(), "tree lookup"
		}
	case kind != "" && n == "entry":
		switch kind {
		case kindMap:
			return O1(), "hash lookup"
		case kindSortedMap:
			return OLogN(), "tree lookup"
		}
	case kind != "" && (n == "get" || n == "getordinal" || n == "item" || n == "at"):
		switch kind {
		case kindMap, kindList, kindArray, kindSet:
			return O1(), "indexed access"
		case kindSortedMap:
			return OLogN(), "tree lookup"
		case kindLinkedList:
			return ON(), "linked-list traversal"
		}
	case kind != "" && (n == "insert" || n == "emplace" || n == "emplace_back"):
		switch kind {
		case kindSet, kindMap:
			return O1(), "amortized hash update"
		case kindSortedSet, kindSortedMap:
			return OLogN(), "tree insertion"
		case kindList, kindArray, kindDeque, kindLinkedList:
			return ON(), "element shift"
		}
	case kind != "" && (n == "add" || n == "push" || n == "append" ||
		n == "put" || n == "enqueue" || n == "pushback"):
		switch kind {
		case kindSet, kindMap:
			return O1(), "amortized hash update"
		case kindSortedSet, kindSortedMap:
			return OLogN(), "tree insertion"
		case kindList, kindArray, kindDeque:
			return O1(), "amortized constant-time append"
		}
	case kind != "" && (n == "remove" || n == "delete" || n == "erase"):
		switch kind {
		case kindSet, kindMap:
			return O1(), "hash removal"
		case kindSortedSet, kindSortedMap:
			return OLogN(), "tree removal"
		}
	}
	switch e.lang {
	case "python":
		switch n {
		case "insort", "insort_left", "insort_right":
			return ON(), "sorted insertion shifts the tail"
		case "insert":
			return ON(), "list insert shifts the tail"
		case "pop":
			if len(args) > 0 {
				return ON(), "list pop shifts the tail"
			}
			return O1(), "pop from end"
		case "nlargest", "nsmallest":
			return ON(), "heap selection over n items"
		case "heapify", "counter", "deque", "defaultdict", "most_common":
			return ON(), "linear construction"
		case "heappush", "heappop", "heappushpop", "heapreplace":
			return OLogN(), "heap operation"
		case "append", "appendleft", "popleft", "setdefault", "get", "items",
			"keys", "values", "add", "discard":
			return O1(), "constant-time collection operation"
		}
	case "javascript", "typescript", "javascriptreact", "typescriptreact":
		switch n {
		case "get", "set", "has", "add", "delete":
			if lrecv := strings.ToLower(cs.recv); lrecv != "" {
				switch lrecv {
				case "map", "set", "weakmap", "weakset":
					return O1(), "hash lookup"
				}
			}
			return O1(), "method call"
		case "push", "pop":
			return O1(), "amortized constant-time array operation"
		case "shift", "unshift":
			return ON(), "array shift moves every element"
		}
	case "swift":
		switch n {
		case "sorted", "sort":
			return ONLogN(), "comparison sort"
		case "firstindex", "lastindex", "index", "removefirst", "removelast",
			"remove", "insert", "contains", "compactmap", "joined",
			"hasprefix", "hassuffix", "lowercased", "uppercased":
			return ON(), "linear scan"
		case "append", "appendcontentsof":
			return O1(), "amortized constant-time append"
		}
	case "java", "kotlin":
		switch n {
		case "sort", "sorted", "sortedby", "sortedwith", "sorteddescending":
			return ONLogN(), "sort call"
		case "binarysearch":
			if len(args) > 0 && len(args[0]) == 1 && isIdentText(args[0][0].text) {
				if e.varTypes[strings.ToLower(args[0][0].text)] == kindLinkedList {
					return ON(), "linked-list binary search traverses links"
				}
			}
			return OLogN(), "binary search"
		case "add", "push", "enqueue":
			if len(args) > 1 {
				return ON(), "element shift"
			}
			return O1(), "amortized constant-time collection update"
		case "insert", "remove", "removeat", "delete", "shift", "unshift":
			return ON(), "element shift"
		case "get", "getordefault", "put", "containskey":
			return O1(), "hash lookup"
		case "contains", "indexof", "tolist", "toset", "toarray", "groupby",
			"associate", "distinct", "firstornull", "any", "all", "none",
			"filter", "map", "flatmap", "mapvalues", "sumof", "count",
			"join", "split", "replace", "substring", "startswith", "endswith":
			return ON(), "linear scan"
		case "arrays", "collections":
			return O1(), "utility namespace"
		}
	case "csharp":
		switch n {
		case "orderby", "orderbydescending", "thenby", "thenbydescending",
			"sort":
			return ONLogN(), "comparison sort"
		case "binarysearch":
			return OLogN(), "binary search"
		case "where", "select", "selectmany", "tolist", "toarray", "todictionary",
			"tolookup", "groupby", "count", "any", "all", "contains", "aggregate",
			"sum", "average", "reverse", "distinct", "concat", "skip", "take",
			"indexof", "find", "findall", "exists", "substring", "split",
			"replace", "startswith", "endswith", "trim":
			return ON(), "linear scan"
		case "add", "push", "enqueue", "pushrange":
			return O1(), "amortized constant-time collection update"
		case "insert", "remove", "removeat", "removeall":
			return ON(), "element shift"
		case "get", "getvalueordefault", "trygetvalue", "containskey", "addorupdate":
			return O1(), "hash lookup"
		}
	case "rust":
		switch n {
		case "chars", "bytes", "lines", "split_whitespace", "split", "insert_str",
			"replace", "find", "starts_with", "ends_with", "trim", "parse":
			return ON(), "linear scan"
		case "len", "is_empty", "capacity":
			return O1(), "constant-time length"
		case "entry":
			if kind == kindSortedMap || kind == kindSortedSet {
				return OLogN(), "tree lookup"
			}
			return O1(), "hash lookup"
		}
	case "c", "cpp":
		switch n {
		case "push_back", "emplace_back", "pop_back", "reserve":
			return O1(), "amortized constant-time vector operation"
		case "insert", "erase", "remove", "remove_if", "rotate":
			return ON(), "element shift"
		case "sort", "stable_sort", "partial_sort", "qsort":
			return ONLogN(), "sort call"
		case "lower_bound", "upper_bound", "binary_search", "equal_range",
			"bsearch":
			return OLogN(), "binary search"
		case "strlen", "strcpy", "strncpy", "strcat", "strcmp", "strncmp",
			"memcpy", "memmove", "memset", "accumulate", "find", "count",
			"for_each", "transform", "copy", "replace":
			return ON(), "linear scan"
		case "size", "empty", "begin", "end", "data":
			return O1(), "container accessor"
		}
	case "php":
		switch n {
		case "sort", "rsort", "usort", "uasort", "uksort", "ksort", "asort",
			"arsort":
			return ONLogN(), "comparison sort"
		case "in_array", "array_search", "array_unique", "array_merge",
			"array_filter", "array_map", "array_reduce", "array_slice",
			"array_splice", "array_keys", "array_values", "array_column",
			"array_flip", "implode", "explode", "strpos", "strrpos",
			"substr_count", "str_repeat", "preg_match":
			return ON(), "linear scan"
		case "array_key_exists", "isset", "count":
			return O1(), "constant-time lookup"
		case "array_push", "array_pop":
			return O1(), "amortized constant-time array update"
		case "array_shift", "array_unshift":
			return ON(), "array shift moves every element"
		}
	}
	return familyCallCost(e.fam, cs.name, cs.recv)
}

func familyCallCost(fam genFamily, name, recv string) (Complexity, string) {
	n := strings.ToLower(name)
	lrecv := strings.ToLower(recv)
	switch fam {
	case famPython:
		switch n {
		case "sorted":
			return ONLogN(), "sort call"
		case "sort":
			if recv != "" {
				return ONLogN(), "sort call"
			}
		case "bisect", "bisect_left", "bisect_right", "insort":
			return OLogN(), "binary search"
		case "sum", "list", "set", "dict", "tuple", "join", "split", "rsplit",
			"replace", "extend", "copy", "strip", "lstrip", "rstrip", "lower",
			"upper", "title", "find", "rfind", "index", "count", "partition":
			return ON(), "linear scan"
		}
	case famJS:
		switch n {
		case "sort", "tosorted":
			return ONLogN(), "sort call"
		case "includes", "indexof", "lastindexof", "find", "findindex",
			"filter", "map", "foreach", "reduce", "reduceright", "some",
			"every", "flat", "flatmap", "join", "concat", "slice", "splice",
			"split", "replace", "replaceall", "match", "matchall", "search",
			"trim", "padstart", "padend":
			return ON(), "linear scan"
		case "keys", "values", "entries":
			if lrecv == "object" {
				return ON(), "linear scan"
			}
		case "parse", "stringify":
			if lrecv == "json" {
				return ON(), "linear scan"
			}
		case "from":
			if lrecv == "array" {
				return ON(), "linear scan"
			}
		}
	case famRust:
		switch n {
		case "sort", "sort_unstable", "sort_by", "sort_by_key",
			"sort_unstable_by", "sort_unstable_by_key", "sort_by_cached_key":
			return ONLogN(), "sort call"
		case "binary_search", "binary_search_by", "binary_search_by_key",
			"partition_point":
			return OLogN(), "binary search"
		case "collect", "contains", "starts_with", "ends_with",
			"find", "position", "extend", "extend_from_slice",
			"retain", "drain", "fold", "for_each", "any", "all",
			"sum", "zip", "enumerate", "take", "skip", "chunks",
			"windows", "map", "filter", "iter", "into_iter":
			return ON(), "linear scan"
		case "remove", "insert":
			return ON(), "element shift"
		}
	case famC, famJava:
		switch n {
		case "sort", "stable_sort", "qsort", "partial_sort", "sort_by":
			return ONLogN(), "sort call"
		case "lower_bound", "upper_bound", "binary_search", "equal_range",
			"bsearch", "binarysearch":
			return OLogN(), "binary search"
		case "strlen", "strcpy", "strncpy", "strcat", "strcmp", "strncmp",
			"memcpy", "memmove", "memset", "find", "count", "contains",
			"indexof", "lastindexof", "split", "replace", "replaceall",
			"substring", "join", "tostring", "equals", "foreach", "stream",
			"collect", "filter", "map", "reduce":
			return ON(), "linear scan"
		}
	}
	return O1(), ""
}

// ---------------- Python ----------------

// iterationCallbacks are methods whose argument is invoked once per element.
var iterationCallbacks = map[string]bool{
	"foreach": true, "for_each": true, "map": true, "filter": true, "reduce": true,
	"reduceright": true, "some": true, "every": true, "find": true,
	"findindex": true, "flatmap": true,
}

// treeChildProps names node properties whose traversal visits each node once.
// Iterating one of them inside a recursive function is a tree/graph descent,
// not a linear rescan on top of the recursion.
var treeChildProps = map[string]bool{
	"children":   true,
	"childnodes": true,
	"next":       true,
	"left":       true,
	"right":      true,
}

func isTreeChildProp(name string) bool { return treeChildProps[strings.ToLower(name)] }

// treeIterableTokens reports whether a loop header iterates a node's children,
// e.g. `for (child of node.children)`, `for c in node.left:`, or `while n.next`.
func treeIterableTokens(ts []genToken) bool {
	for i := 0; i+1 < len(ts); i++ {
		if ts[i].text == "." && isTreeChildProp(ts[i+1].text) {
			return true
		}
	}
	return false
}

type pyLoop struct {
	line    int
	indent  int
	endLine int
	factor  Complexity
	cum     Complexity
	depth   int
	// tree marks loops iterating a node's children (`for c in node.children`).
	// A recursive call inside such a loop descends a tree once per node, so
	// the loop is not an extra O(n) factor on top of the recursion.
	tree bool
}

func (e *genericBigO) pythonBase(f *genericFunc) BigOResult {
	res := BigOResult{C: O1()}
	if f.bodyLo < 0 || f.bodyHi < f.bodyLo || f.lineHi < f.lineLo {
		return res
	}
	loops := e.pyLoops(f)
	nested := func(line int) bool { return e.pythonNestedLine(f, line) }
	for _, lp := range loops {
		res.C = res.C.Max(lp.cum)
		if lp.cum.IsConstant() {
			res.Evidence = append(res.Evidence,
				fmt.Sprintf("constant-bounded loop at line %d → O(1)", lp.line))
		} else if lp.depth > 0 {
			res.Evidence = append(res.Evidence,
				fmt.Sprintf("nested loop at line %d → %s", lp.line, lp.cum))
		} else if lp.factor.NPow == 0 && lp.factor.LogPow > 0 {
			res.Evidence = append(res.Evidence,
				fmt.Sprintf("halving loop at line %d → %s", lp.line, lp.cum))
		} else {
			res.Evidence = append(res.Evidence,
				fmt.Sprintf("loop at line %d → %s", lp.line, lp.cum))
		}
	}
	comp, compEvidence := e.pyComprehensions(f, loops, nested)
	res.Evidence = append(res.Evidence, compEvidence...)
	for ln, c := range comp {
		res.C = res.C.Max(c.Mul(pyLineProduct(loops, ln)))
	}
	sites := callSitesInRange(e.s, f.bodyLo, f.bodyHi)
	for _, cs := range sites {
		if nested(cs.line) {
			continue
		}
		if e.isSelfCall(cs, f) {
			continue
		}
		cost, ev := e.callCost(cs, f, e.siteLibraryCost)
		res.Evidence = append(res.Evidence, ev...)
		root := ""
		if cs.sep != "" {
			if start := e.chainStart(cs.tok-2, f.bodyLo); start >= 0 && isIdentText(e.s.toks[start].text) {
				root = e.s.toks[start].text
			}
		}
		prod := pyLineProduct(loops, cs.line).Mul(e.pyComprehensionProduct(cs.tok, root, f))
		res.C = res.C.Max(cost.Mul(prod))
	}
	e.pythonLinearCopies(f, loops, &res)
	return res
}

// pyComprehensionProduct is how often the comprehensions around tok run it.
// The element expression runs once per combination of all `for` clauses, a
// clause's iterable once per item of the clauses before it, and the first
// iterable once: `sorted(x for x in xs)` and `[f(x) for x in g(xs)]` call
// sorted and g once but f per item. A method of the clause's own item
// (root, as in `line.split()` for `line in text.splitlines()`) works on that
// item's share of the data, so over all items it is one pass and the clause
// does not multiply it.
func (e *genericBigO) pyComprehensionProduct(tok int, root string, f *genericFunc) Complexity {
	toks := e.s.toks
	c := O1()
	for open := f.bodyLo; open < tok && open <= f.bodyHi; open++ {
		switch toks[open].text {
		case "[", "(", "{":
		default:
			continue
		}
		close := e.s.match[open]
		if close < tok {
			continue
		}
		// Top-level `for` keywords, and every clause boundary (`for`, `if`).
		var fors, cuts []int
		for k := open + 1; k < close; k++ {
			switch toks[k].text {
			case "(", "[", "{":
				if m := e.s.match[k]; m > k && m < close {
					k = m
				}
			case "for":
				fors = append(fors, k)
				cuts = append(cuts, k)
			case "if":
				if len(fors) > 0 {
					cuts = append(cuts, k)
				}
			}
		}
		if len(fors) == 0 {
			continue // a plain bracket, not a comprehension
		}
		cuts = append(cuts, close)
		for _, p := range fors {
			end := close
			for _, cut := range cuts {
				if cut > p {
					end = cut
					break
				}
			}
			// tok runs per item of this clause when it sits in the element
			// expression or after the clause's iterable.
			if tok > fors[0] && end > tok {
				continue
			}
			owned := false
			for k := p + 1; k < end && toks[k].text != "in"; k++ {
				owned = owned || (root != "" && toks[k].text == root)
			}
			if !owned {
				c = c.Mul(ON())
			}
		}
	}
	return c
}

// pythonLinearCopies charges slicing with an omitted bound and string
// concatenation inside loops; both copy the remaining/accumulated characters.
func (e *genericBigO) pythonLinearCopies(f *genericFunc, loops []pyLoop, res *BigOResult) {
	for i := f.bodyLo; i <= f.bodyHi && i < len(e.s.toks); i++ {
		if e.pythonNestedLine(f, e.s.toks[i].line) {
			continue
		}
		line := e.s.toks[i].line
		prod := pyLineProduct(loops, line)
		if prod.IsConstant() {
			continue
		}
		switch e.s.toks[i].text {
		case "+=":
			if i-1 >= f.bodyLo && isIdentText(e.s.toks[i-1].text) &&
				e.varTypes[strings.ToLower(e.s.toks[i-1].text)] == kindString {
				res.C = res.C.Max(ON().Mul(prod))
				res.Evidence = append(res.Evidence,
					fmt.Sprintf("string concatenation copies the prefix at line %d → %s", line, ON().Mul(prod)))
			}
		case "=":
			if i-1 >= f.bodyLo && isIdentText(e.s.toks[i-1].text) {
				n := e.s.toks[i-1].text
				if e.varTypes[strings.ToLower(n)] == kindString && i+2 <= f.bodyHi &&
					e.s.toks[i+1].text == n && e.s.toks[i+2].text == "+" {
					res.C = res.C.Max(ON().Mul(prod))
					res.Evidence = append(res.Evidence,
						fmt.Sprintf("string concatenation copies the prefix at line %d → %s", line, ON().Mul(prod)))
				}
			}
		case "[":
			if m := e.s.match[i]; m > i && m <= f.bodyHi {
				if topLevelToken(e.s.toks, i+1, m, ":") >= 0 &&
					(e.s.toks[i+1].text == ":" || e.s.toks[m-1].text == ":") {
					res.C = res.C.Max(ON().Mul(prod))
					res.Evidence = append(res.Evidence,
						fmt.Sprintf("open-ended slice copies the tail at line %d → %s", line, ON().Mul(prod)))
				}
			}
		}
	}
}

func (e *genericBigO) pyLoops(f *genericFunc) []pyLoop {
	var loops []pyLoop
	lineIndent := func(line int) int { return e.s.lineIndent(line) }
	for ln := f.lineLo; ln <= f.lineHi; ln++ {
		if e.pythonNestedLine(f, ln) {
			continue
		}
		mt := strings.TrimSpace(e.s.maskLineString(ln))
		var factor Complexity
		var isLoop bool
		switch {
		case strings.HasPrefix(mt, "for ") || strings.HasPrefix(mt, "async for "):
			isLoop = true
			factor = pyForFactor(mt)
		case strings.HasPrefix(mt, "while "):
			isLoop = true
			factor = ON()
		}
		if !isLoop {
			continue
		}
		tree := false
		if lo, hi := e.lineTokenRange(ln); lo >= 0 && hi >= lo && hi < len(e.s.toks) {
			tree = treeIterableTokens(e.s.toks[lo : hi+1])
		}
		indent := lineIndent(ln)
		end := ln
		for next := ln + 1; next <= f.lineHi; next++ {
			if strings.TrimSpace(e.s.maskLineString(next)) == "" {
				continue
			}
			if lineIndent(next) <= indent {
				break
			}
			end = next
		}
		lp := pyLoop{line: ln, indent: indent, endLine: end, factor: factor, tree: tree}
		if strings.HasPrefix(mt, "while ") {
			condLo, condHi := e.lineTokenRange(ln)
			condStart := -1
			for i := condLo; i <= condHi && i >= 0; i++ {
				if e.s.toks[i].text == "while" {
					condStart = i + 1
					break
				}
			}
			bodyLo, bodyHi := -1, -1
			if end > ln {
				bodyLo, bodyHi = tokenRangeForLines(e.s, ln+1, end)
			} else if condStart >= 0 {
				for i := condStart; i <= condHi; i++ {
					if e.s.toks[i].text == ":" {
						bodyLo, bodyHi = i+1, condHi
						break
					}
				}
			}
			if bodyLo >= 0 && condStart >= 0 {
				condEnd := condHi
				for i := condStart; i <= condHi; i++ {
					if e.s.toks[i].text == ":" {
						condEnd = i - 1
						break
					}
				}
				if loopHasLog(e.s, bodyLo, bodyHi, condStart, condEnd) {
					lp.factor = OLogN()
				}
			}
		}
		lp.cum = lp.factor
		loops = append(loops, lp)
	}
	for i := range loops {
		depth := 0
		cum := loops[i].factor
		for j := range loops {
			if i == j {
				continue
			}
			if loops[j].line < loops[i].line && loops[j].endLine >= loops[i].line &&
				loops[j].indent < loops[i].indent {
				depth++
				cum = cum.Mul(loops[j].factor)
			}
		}
		loops[i].depth = depth
		loops[i].cum = cum
	}
	sort.SliceStable(loops, func(i, j int) bool { return loops[i].line < loops[j].line })
	return loops
}

func pyForFactor(mt string) Complexity {
	idx := strings.Index(mt, " in ")
	if idx < 0 {
		return ON()
	}
	iter := strings.TrimSpace(mt[idx+len(" in "):])
	if c := strings.LastIndex(iter, ":"); c >= 0 {
		iter = strings.TrimSpace(iter[:c])
	}
	if strings.HasPrefix(iter, "range(") && strings.HasSuffix(iter, ")") {
		inner := iter[len("range(") : len(iter)-1]
		args := strings.Split(inner, ",")
		constant := true
		any := false
		for _, a := range args {
			a = strings.TrimSpace(a)
			if a == "" {
				continue
			}
			any = true
			if !isIntText(a) {
				constant = false
			}
		}
		if any && constant {
			return O1()
		}
	}
	return ON()
}

func pyLineProduct(loops []pyLoop, line int) Complexity {
	c := O1()
	for _, lp := range loops {
		if line > lp.line && line <= lp.endLine {
			c = c.Mul(lp.factor)
		}
	}
	return c
}

// pyLineProductNoTree is pyLineProduct for recursive calls: loops that walk a
// tree's children are skipped because the recursion itself accounts for them.
// It also reports whether the line sits inside such a tree loop.
func pyLineProductNoTree(loops []pyLoop, line int) (Complexity, bool) {
	c := O1()
	tree := false
	for _, lp := range loops {
		if line <= lp.line || line > lp.endLine {
			continue
		}
		if lp.tree {
			tree = true
			continue
		}
		c = c.Mul(lp.factor)
	}
	return c, tree
}

func (e *genericBigO) pyComprehensions(f *genericFunc, loops []pyLoop, nested func(int) bool) (map[int]Complexity, []string) {
	out := make(map[int]Complexity)
	var evidence []string
	for ln := f.lineLo; ln <= f.lineHi; ln++ {
		if nested(ln) {
			continue
		}
		lo, hi := e.lineTokenRange(ln)
		if lo < 0 {
			continue
		}
		first := e.s.toks[lo].text
		k := 0
		for i := lo; i <= hi; i++ {
			if e.s.toks[i].text != "for" {
				continue
			}
			if i == lo || (first == "async" && i == lo+1) {
				continue
			}
			k++
		}
		if k == 0 {
			continue
		}
		c := O1()
		for j := 0; j < k; j++ {
			c = c.Mul(ON())
		}
		out[ln] = c
		cum := c.Mul(pyLineProduct(loops, ln))
		evidence = append(evidence, fmt.Sprintf("comprehension at line %d → %s", ln, cum))
	}
	return out, evidence
}

func (e *genericBigO) pythonNestedLine(f *genericFunc, line int) bool {
	for _, r := range e.nestedLines[f] {
		if line >= r.lo && line <= r.hi {
			return true
		}
	}
	return false
}

func (e *genericBigO) lineTokenRange(ln int) (int, int) {
	if len(e.s.toks) == 0 {
		return -1, -1
	}
	first := sort.Search(len(e.s.toks), func(i int) bool { return e.s.toks[i].line >= ln })
	last := sort.Search(len(e.s.toks), func(i int) bool { return e.s.toks[i].line > ln })
	if first >= last {
		return -1, -1
	}
	return first, last - 1
}

// ---------------- brace languages ----------------

type braceLoop struct {
	line   int
	factor Complexity
	cum    Complexity
	depth  int
	bodyLo int
	bodyHi int
	// hdrPer lists header token ranges evaluated once per iteration (a `for`
	// condition/post or a `while` condition), so calls there multiply the
	// loop factor even though they sit outside the body.
	hdrPer []genRange
	// vars are the induction variables declared in the loop header.
	vars map[string]bool
	kind string
	// tree marks loops iterating a node's children (`for (c of node.children)`,
	// `node.children.forEach(...)`). A recursive call inside such a loop is a
	// tree traversal, not an O(n) rescan per recursive frame.
	tree bool
	// owners are the names bound per iteration (the loop pattern, closure
	// parameters, values popped off a worklist or computed from those) and
	// counters the variables the body steps (`top -= 1`); keys say what the
	// loop iterates is reached through and overlap marks `windows(k)`
	// elements, which share items. See generic_amortize.go.
	owners, counters []string
	keys             dataKeys
	overlap          bool
	// kw is the loop keyword (for, foreach, while, do, loop) or "callback";
	// hdrLo..hdrHi is the header, -1 when there is none.
	kw           string
	hdrLo, hdrHi int
	// amortized: an enclosing loop hands this one a part of the data per
	// iteration, so cum is below the plain product of the factors.
	amortized bool
	// pats are the names the loop binds per item (a Rust `for` pattern or
	// the closure's parameters) and srcLo..srcHi the expression it iterates;
	// elemArgs says which closure parameters receive an item (-1: all).
	pats         []pattern
	elemArgs     []int
	srcLo, srcHi int
}

func (e *genericBigO) braceBase(f *genericFunc) BigOResult {
	res := BigOResult{C: O1()}
	if f.bodyLo < 0 || f.bodyHi < f.bodyLo {
		return res
	}
	loops := e.braceLoops(f)
	e.loops = loops
	for _, lp := range loops {
		res.C = res.C.Max(lp.cum)
		if lp.amortized {
			res.Evidence = append(res.Evidence,
				fmt.Sprintf("loop at line %d walks the enclosing iteration's own part of the data (the parts add up to one pass) → %s", lp.line, lp.cum))
			continue
		}
		if lp.kind == "callback" {
			if lp.depth > 0 {
				res.Evidence = append(res.Evidence,
					fmt.Sprintf("nested iteration callback at line %d → %s", lp.line, lp.cum))
			} else {
				res.Evidence = append(res.Evidence,
					fmt.Sprintf("iteration callback at line %d → %s", lp.line, lp.cum))
			}
			continue
		}
		switch {
		case lp.cum.IsConstant():
			res.Evidence = append(res.Evidence,
				fmt.Sprintf("constant-bounded loop at line %d → O(1)", lp.line))
		case lp.depth > 0:
			res.Evidence = append(res.Evidence,
				fmt.Sprintf("nested loop at line %d → %s", lp.line, lp.cum))
		case lp.factor.NPow == 0 && lp.factor.LogPow > 0:
			res.Evidence = append(res.Evidence,
				fmt.Sprintf("halving loop at line %d → %s", lp.line, lp.cum))
		default:
			res.Evidence = append(res.Evidence,
				fmt.Sprintf("loop at line %d → %s", lp.line, lp.cum))
		}
	}
	sites := callSitesInRange(e.s, f.bodyLo, f.bodyHi)
	closures := e.localClosures(f)
	for _, cs := range sites {
		if e.insideNestedBrace(f, cs.tok) {
			continue
		}
		if e.isSelfCall(cs, f) {
			continue
		}
		var cost Complexity
		if _, isClosure := closures[cs.name]; isClosure && cs.sep == "" {
			cost = e.closureCost(f, loops, closures, cs.name, map[string]bool{})
			if !cost.IsConstant() {
				res.Evidence = append(res.Evidence,
					fmt.Sprintf("calls closure %s() at line %d → %s", cs.name, cs.line, cost))
			}
		} else {
			var ev []string
			cost, ev = e.callCost(cs, f, e.siteLibraryCost)
			res.Evidence = append(res.Evidence, ev...)
		}
		prod := e.callProduct(loops, cs.tok, f.bodyLo, nil, cost.NPow > 0)
		res.C = res.C.Max(cost.Mul(prod))
	}
	e.spreadAndConstructorCosts(f, loops, &res)
	e.stringAccumulationCosts(f, loops, &res)
	e.trailingClosureCosts(f, loops, &res)
	e.indexedAccessCosts(f, loops, &res)
	e.swiftStringPropertyCosts(f, loops, &res)
	e.rustMacroCosts(f, loops, &res)
	return res
}

// rustMacroCosts charges format!/write! expansion, which allocates and copies
// the rendered string; inside a loop accumulating output that is quadratic.
func (e *genericBigO) rustMacroCosts(f *genericFunc, loops []braceLoop, res *BigOResult) {
	if e.lang != "rust" {
		return
	}
	for i := f.bodyLo; i+1 <= f.bodyHi && i < len(e.s.toks); i++ {
		if e.insideNestedBrace(f, i) {
			continue
		}
		if e.s.toks[i].text != "format" || e.s.toks[i+1].text != "!" {
			continue
		}
		prod := braceContainerProduct(loops, i)
		res.C = res.C.Max(ON().Mul(prod))
		res.Evidence = append(res.Evidence,
			fmt.Sprintf("format! renders a new string at line %d → %s", e.s.toks[i].line, ON().Mul(prod)))
	}
}

// indexedAccessCosts charges map lookups written as `m[key]`; hash maps are
// O(1) average and tree maps O(log n).
func (e *genericBigO) indexedAccessCosts(f *genericFunc, loops []braceLoop, res *BigOResult) {
	for i := f.bodyLo; i+1 <= f.bodyHi && i < len(e.s.toks); i++ {
		if e.insideNestedBrace(f, i) || !isIdentText(e.s.toks[i].text) ||
			e.s.toks[i+1].text != "[" {
			continue
		}
		kind := e.varTypes[strings.ToLower(e.s.toks[i].text)]
		var cost Complexity
		var label string
		switch kind {
		case kindMap:
			cost, label = O1(), "hash lookup"
		case kindSortedMap:
			cost, label = OLogN(), "tree lookup"
		default:
			continue
		}
		prod := braceContainerProduct(loops, i)
		res.C = res.C.Max(cost.Mul(prod))
		res.Evidence = append(res.Evidence,
			fmt.Sprintf("%s at line %d → %s", label, e.s.toks[i].line, cost.Mul(prod)))
	}
}

// swiftStringPropertyCosts charges String.count and similar property reads.
// Swift strings are BidirectionalCollections, so count walks grapheme
// clusters; Array.count is O(1) and is not charged.
func (e *genericBigO) swiftStringPropertyCosts(f *genericFunc, loops []braceLoop, res *BigOResult) {
	if e.lang != "swift" {
		return
	}
	for i := f.bodyLo; i+2 <= f.bodyHi && i < len(e.s.toks); i++ {
		if e.insideNestedBrace(f, i) || !isIdentText(e.s.toks[i].text) ||
			e.s.toks[i+1].text != "." {
			continue
		}
		name := strings.ToLower(e.s.toks[i+2].text)
		if name != "count" && name != "startindex" && name != "endindex" && name != "index" {
			continue
		}
		if e.varTypes[strings.ToLower(e.s.toks[i].text)] != kindString {
			continue
		}
		prod := braceContainerProduct(loops, i)
		res.C = res.C.Max(ON().Mul(prod))
		res.Evidence = append(res.Evidence,
			fmt.Sprintf("String.%s walks graphemes at line %d → %s", name, e.s.toks[i].line, ON().Mul(prod)))
	}
}

// trailingClosureCosts handles Kotlin/Swift/Rust calls whose last argument is a
// closure: `xs.map { ... }`, `xs.sorted { ... }`, `.firstIndex { ... }`. The
// call itself has the documented cost of the library method; the closure body
// is charged separately when it contains loops.
func (e *genericBigO) trailingClosureCosts(f *genericFunc, loops []braceLoop, res *BigOResult) {
	for i := f.bodyLo; i+1 <= f.bodyHi && i < len(e.s.toks); i++ {
		if e.insideNestedBrace(f, i) {
			continue
		}
		if !isIdentText(e.s.toks[i].text) || i < 1 || e.s.toks[i-1].text != "." ||
			e.s.toks[i+1].text != "{" {
			continue
		}
		name := strings.ToLower(e.s.toks[i].text)
		if iterationCallbacks[name] {
			continue // already modeled as a callback loop
		}
		cost, label := e.trailingClosureCost(name)
		if label == "" {
			continue
		}
		prod := braceContainerProduct(loops, i)
		res.C = res.C.Max(cost.Mul(prod))
		res.Evidence = append(res.Evidence,
			fmt.Sprintf("%s at line %d → %s", label, e.s.toks[i].line, cost.Mul(prod)))
	}
}

func (e *genericBigO) trailingClosureCost(name string) (Complexity, string) {
	switch e.lang {
	case "swift", "kotlin":
		switch name {
		case "sorted", "sortedby", "sortedwith", "sorteddescending", "sortedbydescending":
			return ONLogN(), "comparison sort"
		case "firstindex", "lastindex", "contains", "any", "all", "none",
			"firstornull", "associateby", "groupby", "associate", "map",
			"filter", "compactmap", "flatmap", "foreach", "reduce":
			return ON(), "linear scan"
		}
	case "rust":
		switch name {
		case "sort_by", "sort_by_key", "sort_unstable_by", "sort_unstable_by_key":
			return ONLogN(), "comparison sort"
		case "map", "filter", "fold", "for_each", "any", "all", "position",
			"find", "collect", "sum", "count", "zip", "enumerate",
			"take", "skip", "chunks", "windows":
			return ON(), "linear scan"
		}
	}
	return O1(), ""
}

// stringAccumulationCosts charges `s += x` / `s = s + x` on a string-typed
// local inside a loop. Immutable strings copy the accumulated prefix, so the
// loop becomes quadratic; StringBuilder/List append stays amortized linear.
func (e *genericBigO) stringAccumulationCosts(f *genericFunc, loops []braceLoop, res *BigOResult) {
	for i := f.bodyLo; i <= f.bodyHi && i < len(e.s.toks); i++ {
		if e.insideNestedBrace(f, i) {
			continue
		}
		name := ""
		switch e.s.toks[i].text {
		case "+=":
			if i-1 >= f.bodyLo && isIdentText(e.s.toks[i-1].text) {
				name = e.s.toks[i-1].text
			}
		case "=":
			if i-1 >= f.bodyLo && isIdentText(e.s.toks[i-1].text) {
				n := e.s.toks[i-1].text
				if i+2 <= f.bodyHi && e.s.toks[i+1].text == n && e.s.toks[i+2].text == "+" {
					name = n
				}
			}
		}
		if name == "" || e.varTypes[strings.ToLower(name)] != kindString {
			continue
		}
		prod := braceContainerProduct(loops, i)
		if prod.IsConstant() {
			continue
		}
		res.C = res.C.Max(ON().Mul(prod))
		res.Evidence = append(res.Evidence,
			fmt.Sprintf("string concatenation copies the prefix at line %d → %s", e.s.toks[i].line, ON().Mul(prod)))
	}
}

// spreadAndConstructorCosts charges copying constructors (`[...xs]`,
// `new Set(xs)`, `Set(xs)`) at O(n) times any enclosing loop factor. Spread
// inside a loop copies the accumulated collection every iteration.
func (e *genericBigO) spreadAndConstructorCosts(f *genericFunc, loops []braceLoop, res *BigOResult) {
	for i := f.bodyLo; i <= f.bodyHi && i < len(e.s.toks); i++ {
		if e.insideNestedBrace(f, i) {
			continue
		}
		t := e.s.toks[i]
		switch t.text {
		case "...":
			// The spread operand is copied; a function call such as f(...xs)
			// also copies each argument.
			if i+1 <= f.bodyHi && (isIdentText(e.s.toks[i+1].text) || e.s.toks[i+1].text == "[") {
				prod := braceContainerProduct(loops, i)
				res.C = res.C.Max(ON().Mul(prod))
				res.Evidence = append(res.Evidence,
					fmt.Sprintf("spread copy at line %d → %s", t.line, ON().Mul(prod)))
			}
		case "new":
			if i+1 > f.bodyHi || !isIdentText(e.s.toks[i+1].text) {
				continue
			}
			name := strings.ToLower(e.s.toks[i+1].text)
			if !collectionConstructor(name) {
				continue
			}
			open := i + 2
			for open <= f.bodyHi && e.s.toks[open].text != "(" {
				if e.s.toks[open].text == ";" || e.s.toks[open].text == "{" {
					open = -1
					break
				}
				open++
			}
			if open < 0 || open > f.bodyHi {
				continue
			}
			close := e.s.match[open]
			if close <= open+1 {
				continue // no-argument constructor allocates an empty collection
			}
			prod := braceContainerProduct(loops, i)
			res.C = res.C.Max(ON().Mul(prod))
			res.Evidence = append(res.Evidence,
				fmt.Sprintf("copying %s constructor at line %d → %s", name, t.line, ON().Mul(prod)))
		}
	}
}

func collectionConstructor(name string) bool {
	switch name {
	case "set", "map", "weakmap", "weakset", "array", "list", "hashset",
		"dictionary", "sortedset", "sorteddictionary", "arraylist",
		"linkedlist", "hashmap", "treemap", "vector", "deque", "queue",
		"stack", "bytearray", "stringbuilder":
		return true
	}
	return false
}

func (e *genericBigO) braceLoops(f *genericFunc) []braceLoop {
	var loops []braceLoop
	skipWhile := make(map[int]bool)
	iteration := iterationCallbacks
	for i := f.bodyLo; i <= f.bodyHi && i < len(e.s.toks); i++ {
		if e.insideNestedBrace(f, i) {
			continue
		}
		t := e.s.toks[i].text
		if t == "do" {
			bodyLo, bodyHi := e.s.blockBody(i+1, f.bodyHi)
			lp := braceLoop{line: e.s.toks[i].line, factor: ON(), bodyLo: bodyLo, bodyHi: bodyHi,
				kw: "do", hdrLo: -1, hdrHi: -1}
			// The trailing `while (...) ;` carries the loop condition.
			whileIdx := bodyHi + 1
			if whileIdx < len(e.s.toks) && e.s.toks[whileIdx].text == "}" {
				whileIdx++
			}
			if whileIdx < len(e.s.toks) && e.s.toks[whileIdx].text == "while" {
				if cLo, cHi, _, ok := e.loopParts(whileIdx, f.bodyHi); ok && cLo >= 0 {
					lp.hdrPer = append(lp.hdrPer, genRange{lo: cLo, hi: cHi})
				}
				if _, cLo, cHi, ok := e.loopParts(whileIdx, f.bodyHi); ok &&
					loopHasLog(e.s, bodyLo, bodyHi, cLo, cHi) {
					lp.factor = OLogN()
				}
				if hdrLo, hdrHi, _, ok := e.loopParts(whileIdx, f.bodyHi); ok &&
					hdrLo >= 0 && hdrHi >= hdrLo && hdrHi < len(e.s.toks) {
					lp.tree = treeIterableTokens(e.s.toks[hdrLo : hdrHi+1])
				}
				skipWhile[whileIdx] = true
			}
			loops = append(loops, lp)
			continue
		}
		if t == "loop" && e.fam == famRust {
			bodyLo, bodyHi := e.s.blockBody(i+1, f.bodyHi)
			loops = append(loops, braceLoop{
				line: e.s.toks[i].line, factor: ON(), bodyLo: bodyLo, bodyHi: bodyHi,
				kw: "loop", hdrLo: -1, hdrHi: -1,
			})
			continue
		}
		if t == "for" || t == "while" || t == "foreach" {
			if t == "while" && skipWhile[i] {
				continue
			}
			hdrLo, hdrHi, bodyStart, ok := e.loopParts(i, f.bodyHi)
			if !ok {
				continue
			}
			bodyLo, bodyHi := e.s.blockBody(bodyStart, f.bodyHi)
			lp := braceLoop{line: e.s.toks[i].line, bodyLo: bodyLo, bodyHi: bodyHi,
				kw: t, hdrLo: hdrLo, hdrHi: hdrHi, srcLo: -1, srcHi: -1}
			if hdrLo >= 0 && hdrHi >= hdrLo && hdrHi < len(e.s.toks) {
				lp.vars = loopInitVars(e.s.toks[hdrLo : hdrHi+1])
				lp.tree = treeIterableTokens(e.s.toks[hdrLo : hdrHi+1])
				if e.fam == famRust && t == "for" {
					e.rustForBinding(&lp, hdrLo, hdrHi)
				}
				switch t {
				case "while":
					lp.hdrPer = append(lp.hdrPer, genRange{lo: hdrLo, hi: hdrHi})
				case "for":
					var semis []int
					for k := hdrLo; k <= hdrHi; k++ {
						if e.s.toks[k].text == ";" {
							semis = append(semis, k)
						}
					}
					if len(semis) >= 2 {
						lp.hdrPer = append(lp.hdrPer,
							genRange{lo: semis[0] + 1, hi: semis[1] - 1},
							genRange{lo: semis[1] + 1, hi: hdrHi})
					}
				}
			}
			if t == "for" || t == "foreach" {
				if forConstantBound(e.s.toks[hdrLo:hdrHi+1], enclosingLoopVars(loops, i)) {
					lp.factor = O1()
				} else if loopHasLog(e.s, bodyLo, bodyHi, hdrLo, hdrHi) {
					lp.factor = OLogN()
				} else {
					lp.factor = ON()
				}
			} else {
				if loopHasLog(e.s, bodyLo, bodyHi, hdrLo, hdrHi) {
					lp.factor = OLogN()
				} else {
					lp.factor = ON()
				}
			}
			loops = append(loops, lp)
			continue
		}
		// Rust iterator adapters and collection methods that call a closure
		// per element: `.iter().map(|x| ...)`, `.any(|x| ...)`, `.retain(...)`.
		if e.fam == famRust && isIdentText(t) && i >= 1 && e.s.toks[i-1].text == "." &&
			i+1 <= f.bodyHi && e.s.toks[i+1].text == "(" {
			if lp, ok := e.rustCallbackLoop(i, f.bodyLo, f.bodyHi); ok {
				loops = append(loops, lp)
			}
			continue
		}
		// Iteration callbacks: .map(x => ...), .forEach(function () {...}).
		// Only JavaScript/TypeScript uses array-method callbacks; in other
		// languages `.find(`, `.filter(` and friends are ordinary calls with
		// their own documented cost (C++ map::find is O(log n), not a loop).
		if e.fam == famJS && isIdentText(t) && i+1 <= f.bodyHi && e.s.toks[i+1].text == "(" &&
			i >= 1 && e.s.toks[i-1].text == "." {
			name := strings.ToLower(t)
			if iteration[name] {
				close := e.s.match[i+1]
				if close < 0 || close > f.bodyHi {
					close = f.bodyHi
				}
				loops = append(loops, braceLoop{
					line: e.s.toks[i].line, factor: ON(), kind: "callback",
					bodyLo: i + 2, bodyHi: close - 1,
					// `node.children.forEach(...)`: the iterated collection is
					// the member immediately before the callback method.
					tree: i >= 3 && e.s.toks[i-3].text == "." && isTreeChildProp(e.s.toks[i-2].text),
					kw:   "callback", hdrLo: -1, hdrHi: -1, srcLo: -1, srcHi: -1,
					owners: e.arrowParams(i+2, close-1),
					keys:   e.rustChainOf(i, f.bodyLo).keys,
				})
			}
			continue
		}
		// Trailing-lambda callbacks: Kotlin/Swift `xs.map { ... }`,
		// `xs.filter { ... }`.
		if isIdentText(t) && i >= 1 && e.s.toks[i-1].text == "." &&
			i+1 <= f.bodyHi && e.s.toks[i+1].text == "{" {
			name := strings.ToLower(t)
			if iteration[name] {
				bodyLo, bodyHi := e.s.blockBody(i+1, f.bodyHi)
				loops = append(loops, braceLoop{
					line: e.s.toks[i].line, factor: ON(), kind: "callback",
					bodyLo: bodyLo, bodyHi: bodyHi,
					tree: i >= 3 && e.s.toks[i-3].text == "." && isTreeChildProp(e.s.toks[i-2].text),
					kw:   "callback", hdrLo: -1, hdrHi: -1, srcLo: -1, srcHi: -1,
					owners: e.lambdaParams(bodyLo, bodyHi),
					keys:   e.rustChainOf(i, f.bodyLo).keys,
				})
			}
		}
	}
	for i := range loops {
		e.partition(&loops[i])
	}
	for i := range loops {
		var outer []*braceLoop
		for j := range loops {
			if i == j {
				continue
			}
			if loops[j].bodyLo <= loops[i].bodyLo && loops[i].bodyHi <= loops[j].bodyHi &&
				(loops[j].bodyHi-loops[j].bodyLo) > (loops[i].bodyHi-loops[i].bodyLo) {
				outer = append(outer, &loops[j])
			}
		}
		loops[i].depth = len(outer)
		loops[i].cum = loops[i].factor.Mul(factorChain(outer, loops[i].keys, loops[i].factor.NPow > 0))
		full := loops[i].factor
		for _, lp := range outer {
			full = full.Mul(lp.factor)
		}
		loops[i].amortized = loops[i].cum != full
	}
	sort.SliceStable(loops, func(i, j int) bool {
		if loops[i].line != loops[j].line {
			return loops[i].line < loops[j].line
		}
		return loops[i].bodyLo < loops[j].bodyLo
	})
	return loops
}

func (e *genericBigO) loopParts(kw, limit int) (int, int, int, bool) {
	if kw+1 > limit {
		return 0, 0, 0, false
	}
	if e.s.toks[kw+1].text == "(" {
		close := e.s.match[kw+1]
		if close < 0 {
			return kw + 1, limit, limit + 1, false
		}
		// `for (k, v) in xs {`, Rust/Swift/Kotlin pattern-in-header.
		if close+1 <= limit {
			switch e.s.toks[close+1].text {
			case "in", "of", ":":
				for j := close + 2; j <= limit; j++ {
					if e.s.toks[j].text == "{" {
						return kw + 1, j - 1, j, true
					}
					if e.s.toks[j].text == ";" {
						break
					}
				}
			}
		}
		return kw + 2, close - 1, close + 1, true
	}
	for j := kw + 1; j <= limit; j++ {
		if e.s.toks[j].text == "{" {
			return kw + 1, j - 1, j, true
		}
		if e.s.toks[j].text == ";" {
			return kw + 1, j - 1, j + 1, true
		}
	}
	return kw + 1, limit, limit + 1, false
}

func (s *genSource) blockBody(start, limit int) (int, int) {
	if start > limit || start < 0 {
		return start, start - 1
	}
	if start >= len(s.toks) {
		return start, limit
	}
	if s.toks[start].text == "{" {
		m := s.match[start]
		if m < 0 || m > limit {
			m = limit + 1
		}
		return start + 1, m - 1
	}
	d := s.depth[start]
	for k := start; k <= limit && k < len(s.toks); k++ {
		if s.toks[k].text == "{" {
			m := s.match[k]
			if m > 0 && m <= limit {
				return start, m
			}
			return start, limit
		}
		if s.toks[k].text == ";" && s.depth[k] == d {
			return start, k
		}
	}
	return start, limit
}

func braceContainerProduct(loops []braceLoop, tok int) Complexity {
	c := O1()
	for _, lp := range loops {
		if lp.bodyLo <= tok && tok <= lp.bodyHi {
			c = c.Mul(lp.factor)
			continue
		}
		for _, r := range lp.hdrPer {
			if r.lo <= tok && tok <= r.hi {
				c = c.Mul(lp.factor)
				break
			}
		}
	}
	return c
}

// braceContainerProductNoTree is braceContainerProduct for recursive calls:
// loops over a tree's children are skipped and reported so the recursion is
// not charged an extra O(n) per frame.
func braceContainerProductNoTree(loops []braceLoop, tok int) (Complexity, bool) {
	c := O1()
	tree := false
	for _, lp := range loops {
		if tok < lp.bodyLo || tok > lp.bodyHi {
			continue
		}
		if lp.tree {
			tree = true
			continue
		}
		c = c.Mul(lp.factor)
	}
	return c, tree
}

func (e *genericBigO) insideNestedBrace(f *genericFunc, tok int) bool {
	for _, r := range e.nestedToks[f] {
		if tok >= r.lo && tok <= r.hi {
			return true
		}
	}
	return false
}

func forConstantBound(hdr []genToken, outerVars map[string]bool) bool {
	if len(hdr) == 0 {
		return false
	}
	// C-style condition.
	semis := make([]int, 0, 2)
	for i, t := range hdr {
		if t.text == ";" {
			semis = append(semis, i)
		}
	}
	if len(semis) >= 2 {
		cond := hdr[semis[0]+1 : semis[1]]
		own := firstLoopVar(hdr)
		// Split on &&/|| and test each comparison; `k < 5 && ...` is a bounded
		// loop even when the rest of the condition mentions the input.
		for segLo := 0; segLo < len(cond); {
			segHi := segLo
			for segHi < len(cond) && cond[segHi].text != "&&" && cond[segHi].text != "||" {
				segHi++
			}
			seg := cond[segLo:segHi]
			cmp := -1
			for i, t := range seg {
				switch t.text {
				case "<", "<=", ">", ">=", "!=", "==":
					cmp = i
				}
			}
			if cmp >= 0 {
				left, right := seg[:cmp], seg[cmp+1:]
				if simpleInt(left) || simpleInt(right) ||
					relativeConst(left, own, outerVars) || relativeConst(right, own, outerVars) {
					return true
				}
			}
			segLo = segHi + 1
		}
	}
	// Range literal: Rust/Swift `0..<10` (tokenized as `..` `<`), `0..=10`,
	// Kotlin `0 until 10` / `10 downTo 0`.
	for i, t := range hdr {
		if t.text == ".." || t.text == "..=" {
			rest := hdr[i+1:]
			if len(rest) > 0 && rest[0].text == "<" {
				rest = rest[1:]
			}
			if simpleInt(rest) {
				return true
			}
			break
		}
		if (t.text == "until" || t.text == "downTo" || t.text == "step") && i >= 1 && i+1 < len(hdr) &&
			isIntText(hdr[i-1].text) && isIntText(hdr[i+1].text) {
			return true
		}
	}
	// JS for-of over a small literal array.
	of := -1
	for i, t := range hdr {
		if t.text == "of" || t.text == "in" {
			of = i
		}
	}
	if of >= 0 {
		rest := hdr[of+1:]
		if len(rest) >= 3 && rest[0].text == "[" && rest[len(rest)-1].text == "]" {
			items := rest[1 : len(rest)-1]
			if len(items) <= 16 {
				simple := true
				for _, it := range items {
					if it.text != "," && !isIntText(it.text) {
						simple = false
						break
					}
				}
				if simple {
					return true
				}
			}
		}
	}
	return false
}

var (
	paramGenericRe = regexp.MustCompile(`([A-Za-z_]\w*(?:::\w+)?)\s*<[^;{}()]*?>\s*&?\s*([A-Za-z_]\w*)\s*[,)]`)
	paramArrayRe   = regexp.MustCompile(`([A-Za-z_]\w*)\s*\[\s*\]\s*([A-Za-z_]\w*)\s*[,)]`)
	paramColonRe   = regexp.MustCompile(`([A-Za-z_]\w*)\s*:\s*([A-Za-z_]\w*)\s*[,)]`)
	paramSwiftArr  = regexp.MustCompile(`([A-Za-z_]\w*)\s*:\s*\[\s*([A-Za-z_]\w*)`)
	paramSwiftDic  = regexp.MustCompile(`([A-Za-z_]\w*)\s*:\s*\[\s*([A-Za-z_]\w*)\s*:`)
)

// inferParamKinds derives container/string kinds from parameter annotations in
// a function signature. This is what lets `TreeMap<...> byId` make get() a
// tree lookup and `LinkedList<T> xs` make get() a linear traversal.
func inferParamKinds(sig, lang string) map[string]string {
	out := make(map[string]string)
	add := func(name, typ string) {
		if name == "" || typ == "" {
			return
		}
		if k := containerKindFor(lang, typ); k != "" {
			out[strings.ToLower(name)] = k
			return
		}
		if isStringTypeName(typ) {
			out[strings.ToLower(name)] = kindString
		}
	}
	for _, re := range []*regexp.Regexp{paramGenericRe, paramArrayRe} {
		for _, m := range re.FindAllStringSubmatch(sig, -1) {
			if len(m) < 3 {
				continue
			}
			if re == paramArrayRe {
				out[strings.ToLower(m[2])] = kindArray
				continue
			}
			add(m[2], m[1])
		}
	}
	for _, m := range paramSwiftDic.FindAllStringSubmatch(sig, -1) {
		if len(m) >= 3 {
			out[strings.ToLower(m[1])] = kindMap
		}
	}
	for _, m := range paramSwiftArr.FindAllStringSubmatch(sig, -1) {
		if len(m) >= 3 {
			out[strings.ToLower(m[1])] = kindArray
		}
	}
	for _, m := range paramColonRe.FindAllStringSubmatch(sig, -1) {
		if len(m) >= 3 {
			add(m[1], m[2])
		}
	}
	return out
}

// firstLoopVar returns the first induction variable declared in a loop header.
func firstLoopVar(hdr []genToken) string {
	for i := 0; i+1 < len(hdr); i++ {
		if !isIdentText(hdr[i].text) {
			continue
		}
		switch hdr[i+1].text {
		case "=", ":=", "in", ":":
			return hdr[i].text
		}
	}
	return ""
}

// loopInitVars collects induction variables declared in a loop header.
func loopInitVars(hdr []genToken) map[string]bool {
	out := make(map[string]bool)
	for i := 0; i+1 < len(hdr); i++ {
		if !isIdentText(hdr[i].text) {
			continue
		}
		switch hdr[i+1].text {
		case "=", ":=", "in", ":":
			out[hdr[i].text] = true
		}
	}
	return out
}

// enclosingLoopVars collects induction variables of loops that contain tok.
func enclosingLoopVars(loops []braceLoop, tok int) map[string]bool {
	out := make(map[string]bool)
	for _, lp := range loops {
		if lp.bodyLo <= tok && tok <= lp.bodyHi {
			for v := range lp.vars {
				out[v] = true
			}
		}
	}
	return out
}

// relativeConst reports whether ts is `outerVar +/- constant` for an enclosing
// loop variable, i.e. a fixed-size window rather than a full scan.
func relativeConst(ts []genToken, own string, outer map[string]bool) bool {
	if len(ts) != 3 || (ts[1].text != "+" && ts[1].text != "-") {
		return false
	}
	if isIdentText(ts[0].text) && isIntText(ts[2].text) {
		return outer[ts[0].text] && ts[0].text != own
	}
	if isIntText(ts[0].text) && ts[1].text == "+" && isIdentText(ts[2].text) {
		return outer[ts[2].text] && ts[2].text != own
	}
	return false
}

func hasIntLiteral(ts []genToken, n int) bool {
	for _, t := range ts {
		if isIntText(t.text) && t.text == fmt.Sprintf("%d", n) {
			return true
		}
	}
	return false
}

func simpleInt(ts []genToken) bool {
	return len(ts) == 1 && isIntText(ts[0].text)
}

// boundedExpr reports an expression whose distance from a loop variable is a
// constant, e.g. `i + 5`, `5 + i`, `i - 2`. Such a bound gives a constant trip
// count per outer step, not a linear one.
func boundedExpr(ts []genToken) bool {
	if simpleInt(ts) {
		return true
	}
	if len(ts) == 3 && (ts[1].text == "+" || ts[1].text == "-") {
		if isIdentText(ts[0].text) && isIntText(ts[2].text) {
			return true
		}
		if isIntText(ts[0].text) && ts[1].text == "+" && isIdentText(ts[2].text) {
			return true
		}
	}
	return false
}

// loopHasLog reports whether a loop whose condition identifiers are
// condLo..condHi performs logarithmic halving/doubling inside its body.
func loopHasLog(s *genSource, bodyLo, bodyHi, condLo, condHi int) bool {
	if bodyLo < 0 || bodyHi < bodyLo || condLo < 0 || condHi < condLo {
		return false
	}
	if condHi >= len(s.toks) {
		condHi = len(s.toks) - 1
	}
	if bodyHi >= len(s.toks) {
		bodyHi = len(s.toks) - 1
	}
	if bodyLo >= len(s.toks) {
		return false
	}
	vars := assignedHalvingVars(s.toks[bodyLo : bodyHi+1])
	if len(vars) == 0 {
		return false
	}
	condVars := identVars(s.toks[condLo : condHi+1])
	for v := range vars {
		if condVars[v] {
			return true
		}
	}
	return assignsCondFromVars(s.toks[bodyLo:bodyHi+1], condVars, vars)
}

func identVars(ts []genToken) map[string]bool {
	out := make(map[string]bool)
	for _, t := range ts {
		if isIdentText(t.text) {
			out[t.text] = true
		}
	}
	return out
}

// assignedHalvingVars finds variables assigned a division/shift/multiplication
// or a slice around a midpoint variable in a token stream.
func assignedHalvingVars(ts []genToken) map[string]bool {
	out := make(map[string]bool)
	for i := 0; i < len(ts); i++ {
		if !isIdentText(ts[i].text) {
			continue
		}
		name := ts[i].text
		if i+1 >= len(ts) {
			continue
		}
		op := ts[i+1].text
		j := i + 2
		end := j
		for end < len(ts) && end-j < 24 {
			t := ts[end].text
			if t == ";" || t == "{" || t == "}" {
				break
			}
			if end > j && ts[end].line != ts[i].line {
				break
			}
			end++
		}
		rhs := ts[j:end]
		switch op {
		case "/=", "//=", ">>=", ">>>=":
			out[name] = true
			continue
		case "*=", "<<=":
			if len(rhs) > 0 && isIntText(rhs[0].text) && rhs[0].text != "0" && rhs[0].text != "1" {
				out[name] = true
			}
			continue
		case "=":
			for k := 0; k < len(rhs); k++ {
				if (rhs[k].text == "intdiv" || rhs[k].text == "floor") && hasIntLiteral(rhs[k:], 2) {
					out[name] = true
				}
			}
			for k := 0; k+1 < len(rhs); k++ {
				switch rhs[k].text {
				case "/", "//", "*":
					if isIntText(rhs[k+1].text) && rhs[k+1].text != "0" && rhs[k+1].text != "1" {
						out[name] = true
					}
				case ">>", ">>>", "<<":
					if isIntText(rhs[k+1].text) && rhs[k+1].text != "0" {
						out[name] = true
					}
				}
			}
		}
	}
	// Two-pass: slice bounds around a known midpoint variable are halving too.
	changed := true
	for changed {
		changed = false
		for i := 0; i < len(ts); i++ {
			if !isIdentText(ts[i].text) || i+1 >= len(ts) || ts[i+1].text != "=" {
				continue
			}
			name := ts[i].text
			if out[name] {
				continue
			}
			for j := i + 2; j < len(ts) && j-i < 24; j++ {
				if ts[j].text == ";" || ts[j].text == "{" || ts[j].text == "}" {
					break
				}
				if ts[j].text == "[" {
					for k := j + 1; k < len(ts) && k-j < 12; k++ {
						if ts[k].text == "]" || ts[k].text == ";" {
							break
						}
						if isIdentText(ts[k].text) && out[ts[k].text] {
							out[name] = true
							changed = true
							break
						}
					}
					break
				}
			}
		}
	}
	return out
}

func assignsCondFromVars(ts []genToken, cond, vars map[string]bool) bool {
	for i := 0; i+1 < len(ts); i++ {
		if !isIdentText(ts[i].text) || !cond[ts[i].text] || ts[i+1].text != "=" {
			continue
		}
		for j := i + 2; j < len(ts) && j-i < 12; j++ {
			if ts[j].text == ";" || ts[j].text == "{" || ts[j].text == "}" {
				break
			}
			if isIdentText(ts[j].text) && vars[ts[j].text] {
				return true
			}
		}
	}
	return false
}

// ---------------- local type inference ----------------

// inferVarTypes derives container kinds for local variables from constructor
// calls, typed declarations and literals. It is deliberately syntactic: only
// shapes whose kind is unambiguous are recorded, and unknown variables stay
// unknown so callers keep their conservative cost.
func inferVarTypes(s *genSource, f *genericFunc) map[string]string {
	out := make(map[string]string)
	if f.bodyLo < 0 || f.bodyHi < f.bodyLo {
		return out
	}
	for name, kind := range inferParamKinds(f.fn.Signature, s.lang) {
		out[name] = kind
	}
	lo, hi := f.bodyLo, f.bodyHi
	if hi >= len(s.toks) {
		hi = len(s.toks) - 1
	}
	for i := lo; i <= hi; i++ {
		if s.toks[i].text != "=" {
			continue
		}
		name := assignTargetName(s, i, lo)
		if name == "" {
			continue
		}
		kind := declaredKind(s, i, lo)
		if kind == "" {
			kind = rhsKind(s, i, hi)
		}
		if kind == "" && assignRHSIsStringLiteral(s, i) {
			kind = kindString
		}
		if kind != "" {
			out[strings.ToLower(name)] = kind
		}
	}
	// Declarations without an initializer: `std::set<int> seen;`.
	for i := lo; i <= hi; i++ {
		if !isIdentText(s.toks[i].text) || i+1 > hi {
			continue
		}
		if s.toks[i+1].text != ";" && s.toks[i+1].text != "," {
			continue
		}
		j := i - 1
		if j < lo {
			continue
		}
		var typ string
		if s.toks[j].text == ">" {
			depth := 0
			for ; j >= lo && i-j < 24; j-- {
				switch s.toks[j].text {
				case ">":
					depth++
				case "<":
					depth--
					if depth == 0 {
						if j-1 >= lo && isIdentText(s.toks[j-1].text) {
							typ = s.toks[j-1].text
						}
						j = -1
					}
				}
				if j < 0 {
					break
				}
			}
		} else if isIdentText(s.toks[j].text) {
			typ = s.toks[j].text
		}
		if k := containerKindFor(s.lang, typ); k != "" {
			out[strings.ToLower(s.toks[i].text)] = k
		}
	}
	return out
}

// assignTargetName returns the variable assigned at the "=" token index eq.
func assignTargetName(s *genSource, eq, lo int) string {
	if eq-1 >= lo && isIdentText(s.toks[eq-1].text) {
		return s.toks[eq-1].text
	}
	// `name: Type =`: walk back to the top-level colon and take its left side.
	depth := 0
	for i := eq - 1; i >= lo && eq-i < 32; i-- {
		switch s.toks[i].text {
		case "]", ")", ">", "}":
			depth++
		case "[", "(", "<", "{":
			if depth > 0 {
				depth--
			}
		case ":":
			if depth == 0 && i-1 >= lo && isIdentText(s.toks[i-1].text) {
				return s.toks[i-1].text
			}
		case ";":
			return ""
		}
	}
	return ""
}

// rhsKind classifies the expression starting just after an "=" token.
func rhsKind(s *genSource, eq, hi int) string {
	i := eq + 1
	if i > hi {
		return ""
	}
	switch s.toks[i].text {
	case "new":
		if i+1 <= hi && isIdentText(s.toks[i+1].text) {
			return containerKindFor(s.lang, s.toks[i+1].text)
		}
	case "[":
		if m := s.match[i]; m > i {
			if topLevelToken(s.toks, i+1, m, ":") >= 0 {
				return kindMap
			}
			return kindList
		}
	case "{":
		if m := s.match[i]; m > i {
			if topLevelToken(s.toks, i+1, m, ":") >= 0 {
				return kindMap
			}
			if m > i+1 {
				return kindSet
			}
			return ""
		}
	}
	if isIdentText(s.toks[i].text) {
		name := s.toks[i].text
		// `Set<Int>(...)`, `HashSet<...>(...)`, `Set(...)`, `set()`.
		if k := containerKindFor(s.lang, name); k != "" {
			if i+1 <= hi && (s.toks[i+1].text == "(" || s.toks[i+1].text == "<") {
				return k
			}
		}
		if k := kindForFactory(name); k != "" {
			if i+1 <= hi && s.toks[i+1].text == "(" {
				return k
			}
		}
		// Rust constructors are paths: `HashSet::new()`,
		// `std::collections::BTreeMap::with_capacity(n)`, `HashMap::<K, V>::new()`.
		if s.lang == "rust" {
			for j := i; j+2 <= hi && s.toks[j+1].text == "::"; j += 2 {
				if k := containerKindFor(s.lang, s.toks[j].text); k != "" {
					return k
				}
			}
		}
	}
	if exprIsStringLiteral(s, i) {
		return kindString
	}
	return ""
}

// declaredKind classifies the declared type immediately before `=`.
func declaredKind(s *genSource, eq, lo int) string {
	// `Type name =`, `Type<T> name =`, `name: Type =`.
	if eq-2 >= lo && isIdentText(s.toks[eq-2].text) {
		if k := containerKindFor(s.lang, s.toks[eq-2].text); k != "" {
			return k
		}
		if isStringTypeName(s.toks[eq-2].text) {
			return kindString
		}
	}
	// Generic type: walk back over `<...>`.
	j := eq - 1
	if j >= lo && isIdentText(s.toks[j].text) {
		j--
	}
	if j >= lo && s.toks[j].text == ">" {
		depth := 0
		for ; j >= lo && eq-j < 24; j-- {
			switch s.toks[j].text {
			case ">":
				depth++
			case "<":
				depth--
				if depth == 0 && j-1 >= lo && isIdentText(s.toks[j-1].text) {
					return containerKindFor(s.lang, s.toks[j-1].text)
				}
			case ";", "{", "}":
				return ""
			}
		}
	}
	// `name: Type =` annotation.
	for j = eq - 1; j >= lo && eq-j < 16; j-- {
		if s.toks[j].text == ":" && j+1 <= eq-1 && isIdentText(s.toks[j+1].text) {
			if k := containerKindFor(s.lang, s.toks[j+1].text); k != "" {
				return k
			}
			if isStringTypeName(s.toks[j+1].text) {
				return kindString
			}
			return ""
		}
		if s.toks[j].text == ";" || s.toks[j].text == "{" || s.toks[j].text == "}" {
			break
		}
	}
	return ""
}

const (
	kindSet           = "set"
	kindSortedSet     = "sortedset"
	kindMap           = "map"
	kindSortedMap     = "sortedmap"
	kindList          = "list"
	kindLinkedList    = "linkedlist"
	kindDeque         = "deque"
	kindStringBuilder = "stringbuilder"
	kindString        = "string"
	kindArray         = "array"
)

// containerKindFor applies language semantics to container type names: C++
// std::map/set are trees while unordered_* are hashes; Rust BTree* are trees.
func containerKindFor(lang, name string) string {
	l := strings.ToLower(name)
	if i := strings.LastIndex(l, "::"); i >= 0 {
		l = l[i+2:]
	}
	if lang == "cpp" {
		switch l {
		case "map", "multimap":
			return kindSortedMap
		case "set", "multiset":
			return kindSortedSet
		}
	}
	if lang == "rust" {
		switch l {
		case "btreemap":
			return kindSortedMap
		case "btreeset":
			return kindSortedSet
		case "hashmap":
			return kindMap
		case "hashset":
			return kindSet
		}
	}
	return kindForContainerName(l)
}

func kindForContainerName(name string) string {
	switch strings.ToLower(name) {
	case "set", "hashset", "linkedhashset", "setof", "mutablesetof", "unordered_set",
		"hashsetof", "uniqueset", "frozenset":
		return kindSet
	case "treeset", "sortedset", "sortedsetof", "btreeset":
		return kindSortedSet
	case "map", "hashmap", "dictionary", "unordered_map", "mapof", "mutablemapof",
		"hashmapof", "sortedmapof", "concurrenthashmap":
		return kindMap
	case "sortedmap", "treemap", "sorteddictionary", "btreemap":
		return kindSortedMap
	case "list", "arraylist", "mutablelistof", "listof", "arraylistof",
		"collection", "iterable", "sequenceof":
		return kindList
	case "linkedlist":
		return kindLinkedList
	case "deque", "arraydeque", "queue", "stack":
		return kindDeque
	case "array", "vector", "arrayof", "slice":
		return kindArray
	case "stringbuilder", "stringbuffer":
		return kindStringBuilder
	}
	return ""
}

func kindForFactory(name string) string {
	switch strings.ToLower(name) {
	case "set", "frozenset":
		return kindSet
	case "dict", "defaultdict", "counter", "ordereddict":
		return kindMap
	case "list", "tuple":
		return kindList
	case "deque":
		return kindDeque
	}
	return ""
}

func isStringTypeName(name string) bool {
	switch strings.ToLower(name) {
	case "string", "str", "nsstring":
		return true
	}
	return false
}

// exprIsStringLiteral reports whether the source at token i begins a quoted
// string. String contents are masked, so the original bytes are inspected.
func exprIsStringLiteral(s *genSource, i int) bool {
	if i >= len(s.toks) {
		return false
	}
	pos := s.toks[i].pos
	for pos < len(s.src) {
		switch s.src[pos] {
		case ' ', '\t', '\r', '\n', '(', '[':
			pos++
			continue
		case '"', '\'', '`':
			return true
		}
		if pos >= s.toks[i].pos+8 {
			return false
		}
		break
	}
	return false
}

// assignRHSIsStringLiteral inspects the original bytes after an "=" token.
// String literals are masked out of the token stream, so `s = ""` has no
// tokens on its right-hand side.
func assignRHSIsStringLiteral(s *genSource, eq int) bool {
	if eq < 0 || eq >= len(s.toks) {
		return false
	}
	pos := s.toks[eq].pos + len(s.toks[eq].text)
	for pos < len(s.src) {
		switch s.src[pos] {
		case ' ', '\t', '\r':
			pos++
			continue
		case '\n', ';':
			return false
		case '"', '\'', '`':
			return true
		}
		return false
	}
	return false
}

// ---------------- recursion ----------------

func (e *genericBigO) recursion(f *genericFunc) BigOResult {
	if f.bodyLo < 0 || f.bodyHi < f.bodyLo {
		return BigOResult{}
	}
	sites := callSitesInRange(e.s, f.bodyLo, f.bodyHi)
	var rec []genCallSite
	for _, cs := range sites {
		if !e.isSelfCall(cs, f) {
			continue
		}
		if f.python {
			if e.pythonNestedLine(f, cs.line) {
				continue
			}
		} else if e.insideNestedBrace(f, cs.tok) {
			continue
		}
		rec = append(rec, cs)
	}
	if len(rec) == 0 {
		return BigOResult{}
	}
	vars := assignedHalvingVars(e.s.toks[f.bodyLo : f.bodyHi+1])
	halving, decrement, linear := false, false, false
	var loopProduct func(tok, line int) (Complexity, bool)
	if f.python {
		loops := e.pyLoops(f)
		loopProduct = func(_ int, line int) (Complexity, bool) { return pyLineProductNoTree(loops, line) }
	} else {
		loops := e.braceLoops(f)
		loopProduct = func(tok int, _ int) (Complexity, bool) { return braceContainerProductNoTree(loops, tok) }
	}
	maxProduct := O1()
	treeTraversal := false
	for _, cs := range rec {
		args := callArgs(e.s, cs.tok)
		for _, arg := range args {
			h, d, l := classifyRecursiveArg(arg, vars)
			halving = halving || h
			decrement = decrement || d
			linear = linear || l
		}
		prod, inTree := loopProduct(cs.tok, cs.line)
		treeTraversal = treeTraversal || inTree
		maxProduct = maxProduct.Max(prod)
	}
	recCount := len(rec)
	if recCount >= 2 && !f.python && mutuallyExclusiveCalls(e.s, rec, f.bodyLo, f.bodyHi) {
		// One call per branch executes on a given path, e.g. binary search's
		// two halving calls. It is not an overlapping/exponential tree.
		recCount = 1
	}
	otherLinear := false
	for _, cs := range sites {
		if e.isSelfCall(cs, f) || e.insideNestedBrace(f, cs.tok) {
			continue
		}
		for _, callee := range e.resolve(cs, f) {
			if callee == f {
				continue
			}
			if r := e.sess.engine(callee.file).analyze(callee); !r.C.Exponential && r.C.NPow > 0 {
				otherLinear = true
			}
		}
	}
	memoized := e.hasMemoCache(f)
	var c Complexity
	var shape string
	switch {
	case memoized && recCount >= 2 && !halving && (decrement || linear):
		c, shape = ON(), "memoized recursive calls → O(n) (one evaluation per distinct input)"
	case recCount == 1 && halving:
		c, shape = OLogN(), "single halving recursive call → O(log n)"
	case recCount >= 2 && halving && !decrement:
		c, shape = ONLogN(), "two divide-and-conquer recursive calls → O(n log n)"
	case recCount >= 2 && decrement:
		c, shape = OExp(), "overlapping recursive calls with decremented input → O(2^n)"
	case treeTraversal && !halving && !decrement && maxProduct.IsConstant():
		c, shape = ON(), "recursive call over tree children → O(n) (each node visited once)"
	case recCount == 1:
		c, shape = ON(), "single recursive call → O(n)"
	case !halving && !decrement && otherLinear:
		c, shape = ONLogN(), "two recursive branches plus linear work per level → O(n log n)"
	case !halving && !decrement && linear:
		c, shape = ON(), "recursive traversal → O(n)"
	default:
		c, shape = ON(), "multiple recursive calls → O(n)"
	}
	evidence := []string{fmt.Sprintf("recursive call at line %d; %s", rec[0].line, shape)}
	if !maxProduct.IsConstant() {
		c = c.Mul(maxProduct)
		evidence = append(evidence,
			fmt.Sprintf("recursive call inside a loop at line %d → %s", rec[0].line, c))
	}
	return BigOResult{
		Recursive: true,
		C:         c,
		Evidence:  evidence,
	}
}

// mutuallyExclusiveCalls reports whether every pair of calls sits in opposite
// branches of some if/else. Such calls are alternatives, not both executed.
func mutuallyExclusiveCalls(s *genSource, calls []genCallSite, lo, hi int) bool {
	branches := ifBranchRanges(s, lo, hi)
	if len(branches) == 0 {
		return false
	}
	for i := 0; i < len(calls); i++ {
		for j := i + 1; j < len(calls); j++ {
			if !callsExclusive(branches, calls[i].tok, calls[j].tok) {
				return false
			}
		}
	}
	return true
}

func callsExclusive(branches []ifBranchRange, a, b int) bool {
	for _, br := range branches {
		aThen := br.thenLo <= a && a <= br.thenHi
		bThen := br.thenLo <= b && b <= br.thenHi
		aElse := br.elseLo <= a && a <= br.elseHi
		bElse := br.elseLo <= b && b <= br.elseHi
		if (aThen && bElse) || (aElse && bThen) {
			return true
		}
		// A branch that returns makes everything after it unreachable on that
		// path: `if (...) { return f(...); } ... return f(...);`.
		if br.hasReturn {
			if (aThen && !bThen) || (bThen && !aThen) {
				return true
			}
			if (aElse && !bElse) || (bElse && !aElse) {
				return true
			}
		}
	}
	return false
}

type ifBranchRange struct {
	thenLo, thenHi int
	elseLo, elseHi int
	hasReturn      bool
}

func ifBranchRanges(s *genSource, lo, hi int) []ifBranchRange {
	if hi >= len(s.toks) {
		hi = len(s.toks) - 1
	}
	var out []ifBranchRange
	for i := lo; i <= hi; i++ {
		if s.toks[i].text != "if" {
			continue
		}
		open := i + 1
		for open <= hi && s.toks[open].text != "(" {
			if s.toks[open].text == "{" || s.toks[open].text == ";" {
				open = -1
				break
			}
			open++
		}
		if open < 0 || open > hi || s.toks[open].text != "(" {
			continue
		}
		condClose := s.match[open]
		if condClose < 0 || condClose+1 > hi {
			continue
		}
		thenLo, thenHi := s.blockBody(condClose+1, hi)
		if thenHi < thenLo {
			continue
		}
		br := ifBranchRange{thenLo: thenLo, thenHi: thenHi, elseLo: 0, elseHi: -1}
		for k := thenLo; k <= thenHi; k++ {
			if s.toks[k].text == "return" || s.toks[k].text == "throw" {
				br.hasReturn = true
				break
			}
		}
		next := thenHi + 1
		if next <= hi && s.toks[next].text == "}" {
			next++
		}
		if next <= hi && s.toks[next].text == "else" {
			elseLo, elseHi := s.blockBody(next+1, hi)
			if elseHi >= elseLo {
				br.elseLo, br.elseHi = elseLo, elseHi
			}
		}
		out = append(out, br)
	}
	return out
}

// hasMemoCache reports whether the function reads and writes the same map or
// slice-like cache. It is the syntactic signature of memoized recursion:
// `memo.get(n)` / `memo.set(n, v)`, `memo[n]` / `memo[n] = v`, or a Python
// @lru_cache decorator.
func (e *genericBigO) hasMemoCache(f *genericFunc) bool {
	if f.bodyLo < 0 || f.bodyHi < f.bodyLo {
		return false
	}
	reads := make(map[string]bool)
	writes := make(map[string]bool)
	for i := f.bodyLo; i <= f.bodyHi && i < len(e.s.toks); i++ {
		t := e.s.toks[i]
		if !isIdentText(t.text) {
			continue
		}
		name := strings.ToLower(t.text)
		if i+2 <= f.bodyHi && e.s.toks[i+1].text == "." {
			switch strings.ToLower(e.s.toks[i+2].text) {
			case "get", "getordefault", "trygetvalue", "containskey", "contains",
				"getorput", "getorelse":
				reads[name] = true
				if strings.ToLower(e.s.toks[i+2].text) == "getorput" {
					writes[name] = true
				}
			case "set", "put", "insert", "add", "addorupdate", "store":
				writes[name] = true
			}
		}
		if i+1 <= f.bodyHi && e.s.toks[i+1].text == "[" {
			if close := e.s.match[i+1]; close > i {
				reads[name] = true
				if close+1 <= f.bodyHi && (e.s.toks[close+1].text == "=" || e.s.toks[close+1].text == "+=") {
					writes[name] = true
				}
			}
		}
	}
	for name := range reads {
		if writes[name] {
			return true
		}
	}
	// Python decorators sit before the function signature line.
	if f.python {
		for i := 0; i < len(e.s.toks) && e.s.toks[i].line < f.fn.StartLine; i++ {
			if e.s.toks[i].line < f.fn.StartLine-4 {
				continue
			}
			switch strings.ToLower(e.s.toks[i].text) {
			case "lru_cache", "cache", "functools":
				return true
			}
		}
	}
	return false
}

func callArgs(s *genSource, tok int) [][]genToken {
	if tok+1 >= len(s.toks) || s.toks[tok+1].text != "(" {
		return nil
	}
	open := tok + 1
	close := s.match[open]
	if close < 0 {
		close = len(s.toks)
	}
	if close <= open+1 {
		return nil
	}
	return splitTopLevel(s.toks[open+1:close], ",")
}

func classifyRecursiveArg(ts []genToken, halvingVars map[string]bool) (halving, decrement, linear bool) {
	if len(ts) == 0 {
		return false, false, false
	}
	if len(ts) == 1 && isIntText(ts[0].text) {
		return false, false, false
	}
	hasIdent := false
	for i := 0; i < len(ts); i++ {
		t := ts[i]
		switch t.text {
		case ">>", ">>>", "<<":
			if i+1 < len(ts) && isIntText(ts[i+1].text) {
				halving = true
			}
		case "/", "//":
			if i+1 < len(ts) && isIntText(ts[i+1].text) && ts[i+1].text != "1" {
				halving = true
			}
		case "-":
			if i+1 < len(ts) && isIntText(ts[i+1].text) {
				decrement = true
			}
		case "*":
			if i+1 < len(ts) && isIntText(ts[i+1].text) {
				linear = true
			}
		}
		if isIdentText(t.text) {
			hasIdent = true
			if halvingVars[t.text] {
				halving = true
			}
			switch t.text {
			case "len", "size", "length", "count":
				// f(len(xs)/2) is handled by the division above.
			}
		}
	}
	if halving || decrement {
		return halving, decrement, hasIdent
	}
	return false, false, hasIdent
}
