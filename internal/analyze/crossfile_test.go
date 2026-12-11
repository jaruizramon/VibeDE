package analyze

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"vibede/internal/config"
	"vibede/internal/workspace"
)

// analyzeInProject analyzes entry with every file of files indexed for
// cross-file calls, as the engine does for a workspace.
func analyzeInProject(t *testing.T, files map[string]string, entry string) Analysis {
	t.Helper()
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var parsed []*genFile
	for _, p := range paths {
		f, ok := parseGenericFile(p, workspace.Language(p), []byte(files[p]))
		if !ok {
			t.Fatalf("unsupported %s", p)
		}
		parsed = append(parsed, f)
	}
	a, err := analyzeGenericIn(newGenProject(parsed, false), entry, workspace.Language(entry), []byte(files[entry]))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func mustFn(t *testing.T, a Analysis, name, recv string) *Function {
	t.Helper()
	fn := fnByKey(a, name, recv)
	if fn == nil {
		var have []string
		for _, f := range a.Functions {
			have = append(have, f.Receiver+"."+f.Name)
		}
		t.Fatalf("%s.%s not found in %v", recv, name, have)
	}
	return fn
}

// Shared Rust sources: a scan lives in one file, its callers in others.
var rustSquad = `pub struct Squad { pub leader: u8, pub members: Vec<u8> }
pub struct Squads { pub list: Vec<Squad> }
impl Squads {
    pub fn leader_of(&self, id: u8) -> bool {
        self.list.iter().any(|s| s.leader == id)
    }
}
pub fn count_members(s: &Squads) -> usize {
    let mut n = 0;
    for q in &s.list { n += q.members.len(); }
    n
}
`

var rustGame = `use crate::squad::Squads;
pub struct Pawn { pub id: u8, pub alive: bool }
pub struct Match { pub pawns: Vec<Pawn> }
pub struct Ctx<'a> { pub m: &'a Match, pub squads: &'a mut Squads }
impl Pawn {
    pub fn eye(&self) -> [f32; 3] { [0.0, 0.0, 64.0] }
}
impl Match {
    pub fn pawn(&self, id: u8) -> Option<&Pawn> {
        self.pawns.iter().find(|p| p.id == id)
    }
}
`

func TestCrossFileRustCallsCostTheirDefinition(t *testing.T) {
	cases := []struct {
		name     string
		src      string
		fn, recv string
		want     string
		evidence string
	}{
		{
			name: "method through a typed parameter and a field chain",
			src: `use crate::game::Ctx;
pub fn lead(cx: &mut Ctx, ids: &[u8]) -> usize {
    ids.iter().filter(|id| cx.squads.leader_of(**id)).count()
}
`,
			fn: "lead", want: "O(n²)", evidence: "calls Squads.leader_of() [src/squad.rs:4]",
		},
		{
			name: "tuple let, Option payload and a closure over a typed vector",
			src: `use crate::game::Ctx;
pub fn alive_leaders(cx: &mut Ctx, id: u8) -> usize {
    let (m, sq) = (cx.m, &cx.squads);
    let Some(p) = m.pawn(id) else { return 0 };
    m.pawns.iter().filter(|q| q.alive && sq.leader_of(q.id) && p.alive).count()
}
`,
			fn: "alive_leaders", want: "O(n²)", evidence: "calls Squads.leader_of()",
		},
		{
			name: "a linear method inside a loop multiplies",
			src: `use crate::game::Match;
pub fn all_found(m: &Match, ids: &[u8]) -> bool {
    for id in ids { if m.pawn(*id).is_none() { return false; } }
    true
}
`,
			fn: "all_found", want: "O(n²)", evidence: "calls Match.pawn() [src/game.rs:9]",
		},
		{
			name: "a function returning an array is found and costed",
			src: `use crate::game::Match;
fn counts(m: &Match) -> [usize; 2] { [m.pawns.len(), m.pawns.iter().filter(|p| p.alive).count()] }
pub fn tally(ms: &[Match]) -> usize {
    let mut t = 0;
    for m in ms { t += counts(m)[1]; }
    t
}
`,
			fn: "tally", want: "O(n²)", evidence: "calls counts()",
		},
		{
			name: "module-qualified free function",
			src: `pub fn total(s: &crate::squad::Squads, k: usize) -> usize {
    let mut t = 0;
    for _ in 0..k { t += crate::squad::count_members(s); }
    t
}
`,
			fn: "total", want: "O(n²)", evidence: "calls count_members() [src/squad.rs:8]",
		},
		{
			name: "Self:: path inside an impl",
			src: `pub struct Grid { pub cells: Vec<u8> }
impl Grid {
    fn sum(v: &[u8]) -> u32 { let mut t = 0; for x in v { t += *x as u32; } t }
    pub fn rows(&self, n: usize) -> u32 {
        let mut t = 0;
        for _ in 0..n { t += Self::sum(&self.cells); }
        t
    }
}
`,
			fn: "rows", recv: "Grid", want: "O(n²)",
		},
		{
			name: "a std method is not a same-named project function",
			src: `fn len(v: &[u8]) -> usize { let mut c = 0; for _ in v { c += 1; } c }
pub fn sizes(vs: &[Vec<u8>]) -> usize {
    let mut t = 0;
    for v in vs { t += v.len(); }
    t + len(&vs[0])
}
`,
			fn: "sizes", want: "O(n)",
		},
		{
			name: "a function value called by name is not the project function of that name",
			src: `pub fn apply(count_members: impl Fn(u8) -> usize, x: u8) -> usize {
    count_members(x)
}
`,
			fn: "apply", want: "O(1)",
		},
		{
			name: "Type:: path outside the impl",
			src: `pub struct Grid { pub cells: Vec<u8> }
impl Grid {
    pub fn weight(v: &[u8]) -> u32 { let mut t = 0; for x in v { t += *x as u32; } t }
}
pub fn outside(g: &Grid, n: usize) -> u32 {
    let mut t = 0;
    for _ in 0..n { t += Grid::weight(&g.cells); }
    t
}
`,
			fn: "outside", want: "O(n²)",
		},
		{
			name: "an untyped receiver resolves by name only when the arity fits",
			src: `pub fn probe(xs: &[u8]) -> usize {
    let sq = load_squads();
    let mut t = 0;
    for _ in xs { if sq.leader_of() { t += 1; } }
    t
}
`,
			fn: "probe", want: "O(n)",
		},
		{
			name: "literal arguments run the callee on a fixed input",
			src: `pub fn ring(n: usize) -> Vec<u32> { let mut v = Vec::new(); for i in 0..n { v.push(i as u32); } v }
pub fn icon() -> usize { ring(32).len() }
`,
			fn: "icon", want: "O(1)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := analyzeInProject(t, map[string]string{
				"src/squad.rs": rustSquad, "src/game.rs": rustGame, "src/entry.rs": tc.src,
			}, "src/entry.rs")
			fn := mustFn(t, a, tc.fn, tc.recv)
			if fn.BigO != tc.want {
				t.Fatalf("%s = %s, want %s (evidence %v)", tc.fn, fn.BigO, tc.want, fn.Evidence)
			}
			if tc.evidence != "" && !hasEvidence(fn, tc.evidence) {
				t.Fatalf("%s evidence = %v, want %q", tc.fn, fn.Evidence, tc.evidence)
			}
		})
	}
}

func TestCrossFileRustLibraryReceiversStayLibraryCalls(t *testing.T) {
	files := map[string]string{
		// The only project method called release is a linear scan.
		"src/squad.rs": `pub struct Squads { pub list: Vec<u8> }
impl Squads {
    pub fn release(&mut self, id: u8) { self.list.retain(|x| *x != id); }
}
`,
		"src/input.rs": `pub fn unpress(keys: &mut Res<ButtonInput<KeyCode>>, held: &[KeyCode]) {
    for k in held { keys.release(*k); }
}
pub fn reset(held: &[u8]) {
    for _ in held { BevyInput::new().release(1); }
}
pub fn press(world: &mut World, held: &[u8]) {
    for _ in held { world.resource_mut().release(1); }
}
`,
	}
	a := analyzeInProject(t, files, "src/input.rs")
	for _, name := range []string{"unpress", "reset", "press"} {
		if fn := mustFn(t, a, name, ""); fn.BigO != "O(n)" {
			t.Fatalf("%s = %s, want O(n): a library receiver must not resolve to Squads.release (evidence %v)", name, fn.BigO, fn.Evidence)
		}
	}
	// With an untyped receiver the one project method of that name is used.
	files["src/input.rs"] = `pub fn drop_all(s: &mut crate::squad::Squads, ids: &[u8]) {
    let sq = s;
    for id in ids { sq.release(*id); }
}
`
	a = analyzeInProject(t, files, "src/input.rs")
	if fn := mustFn(t, a, "drop_all", ""); fn.BigO != "O(n²)" {
		t.Fatalf("drop_all = %s, want O(n²) (evidence %v)", fn.BigO, fn.Evidence)
	}
}

func TestCrossFileRustIntegrationTestFilesAreTheirOwnCrate(t *testing.T) {
	files := map[string]string{
		"tests/fire.rs": `fn frame(v: &[u8]) -> usize { let mut c = 0; for _ in v { for _ in v { c += 1; } } c }
`,
		"src/exit.rs": `pub fn idle(ws: &[Vec<u8>]) -> usize {
    let mut t = 0;
    for w in ws { t += frame(w); }
    t
}
`,
	}
	a := analyzeInProject(t, files, "src/exit.rs")
	if fn := mustFn(t, a, "idle", ""); fn.BigO != "O(n)" {
		t.Fatalf("idle = %s, want O(n): tests/fire.rs is not callable from src (evidence %v)", fn.BigO, fn.Evidence)
	}
}

func TestRustCharLiteralsKeepBracketsBalanced(t *testing.T) {
	a := mustAnalyze(t, "lex.rs", "rust", `fn is_open(c: char) -> bool { matches!(c, '(' | '[' | '{' | '"' | '\'') }
fn after(xs: &[u32]) -> u32 { let mut t = 0; for x in xs { for y in xs { t += x * y; } } t }
`)
	for _, n := range a.Notes {
		if strings.HasPrefix(n, "unbalanced") {
			t.Fatalf("char literals lexed as brackets: %v", a.Notes)
		}
	}
	if fn := mustFn(t, a, "after", ""); fn.BigO != "O(n²)" {
		t.Fatalf("after = %s, want O(n²)", fn.BigO)
	}
}

func TestCrossFilePythonAndTypeScript(t *testing.T) {
	py := analyzeInProject(t, map[string]string{
		"pkg/utils.py": "def total(xs):\n    s = 0\n    for x in xs:\n        s += x\n    return s\n",
		"pkg/model.py": "class Store:\n    def find(self, k):\n        for item in self.items:\n            if item == k:\n                return item\n",
		"pkg/main.py":  "import utils\nfrom model import Store\n\ndef report(rows):\n    out = []\n    for r in rows:\n        out.append(utils.total(r))\n    return out\n\ndef lookup(keys):\n    st = Store()\n    return [st.find(k) for k in keys]\n",
	}, "pkg/main.py")
	if fn := mustFn(t, py, "report", ""); fn.BigO != "O(n²)" {
		t.Fatalf("report = %s, want O(n²) (evidence %v)", fn.BigO, fn.Evidence)
	}
	if fn := mustFn(t, py, "lookup", ""); fn.BigO != "O(n²)" {
		t.Fatalf("lookup = %s, want O(n²) (evidence %v)", fn.BigO, fn.Evidence)
	}
	ts := analyzeInProject(t, map[string]string{
		"src/index.ts": "export class Index {\n  keys: string[] = [];\n  has(k: string): boolean {\n    for (const x of this.keys) { if (x === k) return true; }\n    return false;\n  }\n}\n",
		"src/main.ts":  "import { Index } from './index';\nexport function missing(ix: Index, ks: string[]): number {\n  let n = 0;\n  for (const k of ks) { if (!ix.has(k)) n++; }\n  return n;\n}\n",
	}, "src/main.ts")
	if fn := mustFn(t, ts, "missing", ""); fn.BigO != "O(n²)" {
		t.Fatalf("missing = %s, want O(n²) (evidence %v)", fn.BigO, fn.Evidence)
	}
}

func TestGoMethodCallsCostTheirDefinition(t *testing.T) {
	a, err := analyzeGo("store.go", []byte(`package store

type Store struct{ items []int }

func (s *Store) Has(k int) bool {
	for _, x := range s.items {
		if x == k {
			return true
		}
	}
	return false
}

func Missing(s *Store, keys []int) int {
	n := 0
	for _, k := range keys {
		if !s.Has(k) {
			n++
		}
	}
	return n
}
`))
	if err != nil {
		t.Fatal(err)
	}
	if fn := mustFn(t, a, "Missing", ""); fn.BigO != "O(n²)" || !hasEvidence(fn, "calls Store.Has() at line 17") {
		t.Fatalf("Missing = %s (evidence %v), want O(n²) through Store.Has", fn.BigO, fn.Evidence)
	}
}

// writeTree creates files under a fresh workspace and returns an engine on it.
func writeTree(t *testing.T, files map[string]string) (*Engine, string) {
	t.Helper()
	root := t.TempDir()
	for p, src := range files {
		writeFile(t, root, p, src)
	}
	cfg := config.Config{Root: root, Ignore: config.DefaultIgnore, Limits: config.DefaultLimits()}
	return NewEngine(workspace.New(cfg), cfg), root
}

func writeFile(t *testing.T, root, rel, src string) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
}

func engineFn(t *testing.T, e *Engine, rel, name, recv string) *Function {
	t.Helper()
	a, err := e.Analyze(rel)
	if err != nil {
		t.Fatal(err)
	}
	return mustFn(t, a, name, recv)
}

func TestEngineGoCallsAcrossFilesAndPackages(t *testing.T) {
	e, root := writeTree(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.22\n",
		"store/store.go": `package store

type Store struct{ items []int }

func (s *Store) Has(k int) bool {
	for _, x := range s.items {
		if x == k {
			return true
		}
	}
	return false
}
`,
		"store/report.go": `package store

func Missing(s *Store, keys []int) int {
	n := 0
	for _, k := range keys {
		if !s.Has(k) {
			n++
		}
	}
	return n
}
`,
		"cmd/main.go": `package main

import "example.com/app/store"

func run(s *store.Store, batches [][]int) int {
	t := 0
	for _, b := range batches {
		t += store.Missing(s, b)
	}
	return t
}
`,
	})
	if fn := engineFn(t, e, "store/report.go", "Missing", ""); fn.BigO != "O(n²)" ||
		!hasEvidence(fn, "calls Store.Has() [store/store.go:5]") {
		t.Fatalf("Missing = %s (evidence %v), want O(n²) through store.go", fn.BigO, fn.Evidence)
	}
	if fn := engineFn(t, e, "cmd/main.go", "run", ""); fn.BigO != "O(n³)" ||
		!hasEvidence(fn, "calls Missing() [store/report.go:3]") {
		t.Fatalf("run = %s (evidence %v), want O(n³) through the store package", fn.BigO, fn.Evidence)
	}

	// The callee becomes a constant-time lookup: callers follow once the
	// watcher reports the change.
	writeFile(t, root, "store/store.go", `package store

type Store struct{ items map[int]bool }

func (s *Store) Has(k int) bool { return s.items[k] }
`)
	e.Invalidate("store/store.go")
	if fn := engineFn(t, e, "store/report.go", "Missing", ""); fn.BigO != "O(n)" {
		t.Fatalf("after the change Missing = %s (evidence %v), want O(n)", fn.BigO, fn.Evidence)
	}
	if fn := engineFn(t, e, "cmd/main.go", "run", ""); fn.BigO != "O(n²)" {
		t.Fatalf("after the change run = %s (evidence %v), want O(n²)", fn.BigO, fn.Evidence)
	}
}

func TestEngineRustCallsAcrossFilesFollowChanges(t *testing.T) {
	e, root := writeTree(t, map[string]string{
		"sim/src/squad.rs": rustSquad,
		"sim/src/game.rs":  rustGame,
		"sim/src/bots.rs": `use crate::game::Ctx;
pub fn lead(cx: &mut Ctx, ids: &[u8]) -> usize {
    ids.iter().filter(|id| cx.squads.leader_of(**id)).count()
}
`,
	})
	if fn := engineFn(t, e, "sim/src/bots.rs", "lead", ""); fn.BigO != "O(n²)" {
		t.Fatalf("lead = %s (evidence %v), want O(n²)", fn.BigO, fn.Evidence)
	}
	writeFile(t, root, "sim/src/squad.rs", strings.Replace(rustSquad,
		"self.list.iter().any(|s| s.leader == id)", "self.list.first().is_some_and(|s| s.leader == id)", 1))
	e.Invalidate("sim/src/squad.rs")
	if fn := engineFn(t, e, "sim/src/bots.rs", "lead", ""); fn.BigO != "O(n)" {
		t.Fatalf("after the change lead = %s (evidence %v), want O(n)", fn.BigO, fn.Evidence)
	}
}

func TestEvidenceCapKeepsTheCostliestLines(t *testing.T) {
	// The cap ranks lines by the Big-O they end with, so every notation
	// String writes must read back unchanged.
	for _, c := range []Complexity{O1(), ON(), OLogN(), ONLogN(), OExp(), {NPow: 2}, {NPow: 4},
		{NPow: 7, LogPow: 1}, {NPow: 2, LogPow: 2}, {NPow: 1, LogPow: 5}, {Exponential: true, NPow: 2}} {
		if got, ok := parseBigO("calls f() at line 3 → " + c.String()); !ok || got != c {
			t.Fatalf("%s reads back as %s", c, got)
		}
	}
	var b strings.Builder
	b.WriteString("fn long(xs: &[u32], ys: &[u32]) -> usize {\n    let mut t = 0;\n")
	for i := 0; i < 40; i++ {
		b.WriteString("    t += xs.iter().filter(|x| **x > 1).count();\n")
	}
	b.WriteString("    for x in xs { for y in ys { for z in ys { t += (x + y + z) as usize; } } }\n    t\n}\n")
	fn := mustFn(t, mustAnalyze(t, "long.rs", "rust", b.String()), "long", "")
	if fn.BigO != "O(n³)" || len(fn.Evidence) != maxEvidence || !hasEvidence(fn, "→ O(n³)") {
		t.Fatalf("long = %s with %d evidence lines; the O(n³) loop must be listed: %v", fn.BigO, len(fn.Evidence), fn.Evidence)
	}
}
