package analyze

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// corpusCase is one researched function with its conventional Big-O. The
// corpus is grouped by language and covers loops, recursion, documented
// library costs and the idioms that commonly fool a static estimator.
type corpusCase struct {
	ID       string `json:"id"`
	Lang     string `json:"lang"`
	File     string `json:"file"`
	Code     string `json:"code"`
	Function string `json:"function"`
	Expected string `json:"expected"`
	Why      string `json:"why"`
	Source   string `json:"source"`
}

func TestBigOCorpus(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "bigo_corpus.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []corpusCase
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) < 200 {
		t.Fatalf("corpus has %d cases; expected the full researched set", len(cases))
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.Lang+"/"+tc.ID, func(t *testing.T) {
			ext := filepath.Ext(tc.File)
			if ext == "" {
				ext = ".txt"
			}
			var a Analysis
			var err error
			if tc.Lang == "go" {
				a, err = analyzeGo("x"+ext, []byte(tc.Code))
			} else {
				a, err = analyzeGeneric("x"+ext, tc.Lang, []byte(tc.Code))
			}
			if err != nil {
				t.Fatalf("analyze: %v", err)
			}
			var fn *Function
			for i := range a.Functions {
				f := &a.Functions[i]
				name := f.Name
				if f.Receiver != "" {
					name = f.Receiver + "." + f.Name
				}
				if name == tc.Function || f.Name == tc.Function {
					fn = f
					break
				}
			}
			if fn == nil {
				names := make([]string, 0, len(a.Functions))
				for _, f := range a.Functions {
					names = append(names, f.Name)
				}
				t.Fatalf("function %q not found (have %s)", tc.Function, strings.Join(names, ", "))
			}
			if fn.BigO != tc.Expected {
				t.Fatalf("%s = %s, want %s\nevidence: %s\nwhy: %s", tc.Function, fn.BigO, tc.Expected,
					strings.Join(fn.Evidence, " | "), tc.Why)
			}
		})
	}
}
