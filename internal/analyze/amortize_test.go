package analyze

import (
	"strings"
	"testing"
)

// Nested loops over the enclosing iteration's own part of the data add up to
// one pass; loops whose bounds move with a variable, scan unrelated data, or
// scan a growing accumulator still multiply.
func TestPartitionLoopsAddUpToOnePass(t *testing.T) {
	const onePass = "the parts add up to one pass"
	cases := []struct {
		name, lang, src, fn, want string // fn may be Type.name
	}{
		{"rust CSR offsets", "rust", `fn f(start: &[usize], nodes: &[u32], cells: usize) -> u32 {
    let mut t = 0;
    for c in 0..cells { for m in start[c]..start[c + 1] { t += nodes[m]; } }
    t
}`, "f", "O(n)"},
		{"rust CSR slice", "rust", `fn f(start: &[usize], nodes: &[u32], cells: usize) -> u32 {
    let mut t = 0;
    for c in 0..cells { for &m in &nodes[start[c]..start[c + 1]] { t += m; } }
    t
}`, "f", "O(n)"},
		{"rust explicit-stack tree walk", "rust", `fn f(tree: &[Node], order: &[u32]) -> u32 {
    let mut stack = [0u32; 64];
    let (mut top, mut t) = (1, 0);
    while top > 0 {
        top -= 1;
        let at = stack[top];
        let node = &tree[at as usize];
        if node.count > 0 {
            for &b in &order[node.start as usize..(node.start + node.count) as usize] { t += b; }
        } else { stack[top] = node.left; top += 1; }
    }
    t
}`, "f", "O(n)"},
		{"rust BFS worklist", "rust", `fn f(adj: &Vec<Vec<usize>>) -> usize {
    let mut q = std::collections::VecDeque::new();
    q.push_back(0);
    let mut c = 0;
    while let Some(u) = q.pop_front() { c += 1; for &v in &adj[u] { q.push_back(v); } }
    c
}`, "f", "O(n)"},
		{"rust members of members", "rust", `fn f(rows: &[Row]) -> usize { let mut t = 0; for r in rows { for c in &r.cells { t += *c; } } t }`, "f", "O(n)"},
		{"rust member size", "rust", `fn f(rows: &[Vec<u8>]) -> usize { let mut t = 0; for r in rows { for i in 0..r.len() { t += r[i] as usize; } } t }`, "f", "O(n)"},
		{"java offsets and get()", "java", `class G {
    int f(int[] start, int[] nodes, int cells, java.util.List<java.util.List<Integer>> adj) {
        int t = 0;
        for (int c = 0; c < cells; c++) { for (int k = start[c]; k < start[c + 1]; k++) { t += nodes[k]; } }
        java.util.ArrayDeque<Integer> q = new java.util.ArrayDeque<>();
        while (!q.isEmpty()) { int u = q.poll(); for (int v : adj.get(u)) { q.add(v); } }
        return t;
    }
}`, "G.f", "O(n)"},
		{"typescript for-of and callbacks", "typescript", `export function f(rs: Row[]): number {
  let t = 0;
  for (const r of rs) { for (const c of r.cells) { t += c; } }
  rs.forEach(r => r.cells.forEach(c => { t += c; }));
  return t;
}`, "f", "O(n)"},

		{"trap: triangular bounds", "rust", `fn f(xs: &[u32]) -> u32 { let mut t = 0; for i in 0..xs.len() { for j in i..xs.len() { t += xs[j]; } } t }`, "f", "O(n²)"},
		{"trap: suffix slice", "rust", `fn f(xs: &[u32]) -> u32 { let mut t = 0; for i in 0..xs.len() { let s = &xs[i..]; for x in s.iter() { t += x; } } t }`, "f", "O(n²)"},
		{"trap: growing string", "rust", `fn f(xs: &[u32]) -> usize { let mut s = String::new(); let mut t = 0; for _ in xs { s += "ab"; for _c in s.chars() { t += 1; } } t }`, "f", "O(n²)"},
		{"trap: growing array", "typescript", `export function f(xs: number[]): number[] {
  let out: number[] = [];
  for (const v of xs) { let seen = false; for (const u of out) { if (u === v) seen = true; } if (!seen) out = [...out, v]; }
  return out;
}`, "f", "O(n²)"},
		{"trap: a part's size plus a variable", "rust", `fn f(rows: &[Vec<u8>], n: usize) -> usize { let mut t = 0; for r in rows { for _ in 0..r.len() + n { t += 1; } } t }`, "f", "O(n²)"},
		{"trap: unrelated inner data", "rust", `fn f(xs: &[u32], ys: &[u32]) -> u32 { let mut t = 0; for x in xs { for y in ys { t += x * y; } } t }`, "f", "O(n²)"},
		{"trap: a looked-up value is not a size", "rust", `fn f(w: &[usize]) -> usize { let mut t = 0; for i in 0..w.len() { for _ in 0..w[i] { t += 1; } } t }`, "f", "O(n²)"},
		{"trap: a log search per part does not sum to log", "rust", `fn f(rows: &[Vec<u32>]) -> usize { rows.iter().filter(|r| r.binary_search(&3).is_ok()).count() }`, "f", "O(n log n)"},
		{"trap: per-part scan inside an unrelated loop", "rust", `fn f(rows: &[Row], ys: &[u32]) -> usize { let mut t = 0; for r in rows { for _y in ys { t += r.cells.iter().count(); } } t }`, "f", "O(n²)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recv, name, ok := strings.Cut(tc.fn, ".")
			if !ok {
				recv, name = "", tc.fn
			}
			fn := mustFn(t, mustAnalyze(t, "f", tc.lang, tc.src), name, recv)
			if fn.BigO != tc.want {
				t.Fatalf("%s = %s, want %s (evidence %v)", tc.fn, fn.BigO, tc.want, fn.Evidence)
			}
			if tc.want == "O(n)" && !hasEvidence(fn, onePass) {
				t.Fatalf("evidence must say why the nested loop collapsed: %v", fn.Evidence)
			}
		})
	}
}

func TestGoPartitionLoopsAddUpToOnePass(t *testing.T) {
	a, err := analyzeGo("p.go", []byte(`package p

type Node struct{ start, count, left int }
type Row struct{ cells []int }

func CSR(start, nodes []int, cells int) int {
	t := 0
	for c := 0; c < cells; c++ {
		for k := start[c]; k < start[c+1]; k++ {
			t += nodes[k]
		}
	}
	return t
}

func BFS(adj [][]int) int {
	q, c := []int{0}, 0
	for len(q) > 0 {
		u := q[0]
		q = q[1:]
		c++
		for _, v := range adj[u] {
			q = append(q, v)
		}
	}
	return c
}

func Stack(tree []Node, order []int) int {
	st, t := []int{0}, 0
	for len(st) > 0 {
		at := st[len(st)-1]
		st = st[:len(st)-1]
		n := tree[at]
		if n.count > 0 {
			for _, b := range order[n.start : n.start+n.count] {
				t += b
			}
		} else {
			st = append(st, n.left)
		}
	}
	return t
}

func Members(rows []Row) int {
	t := 0
	for _, r := range rows {
		for _, x := range r.cells {
			t += x
		}
	}
	return t
}

func Suffix(xs []int) int {
	t := 0
	for i := range xs {
		for _, x := range xs[i:] {
			t += x
		}
	}
	return t
}

func SuffixLet(xs []int) int {
	t := 0
	for i := range xs {
		s := xs[i:]
		for _, x := range s {
			t += x
		}
	}
	return t
}

func Grow(xs []int) []int {
	var out []int
	for _, v := range xs {
		for _, u := range out {
			if u == v {
				break
			}
		}
		out = append(out, v)
	}
	return out
}
`))
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"CSR": "O(n)", "BFS": "O(n)", "Stack": "O(n)", "Members": "O(n)",
		"Suffix": "O(n²)", "SuffixLet": "O(n²)", "Grow": "O(n²)",
	} {
		fn := mustFn(t, a, name, "")
		if fn.BigO != want {
			t.Errorf("%s = %s, want %s (evidence %v)", name, fn.BigO, want, fn.Evidence)
		}
		if want == "O(n)" && !hasEvidence(fn, "the parts add up to one pass") {
			t.Errorf("%s evidence must say why the nested loop collapsed: %v", name, fn.Evidence)
		}
	}
}
