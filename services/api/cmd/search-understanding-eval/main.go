// search-understanding-eval runs the frozen query-understanding annotation
// report (extraction F1, negation precision/recall, intent accuracy).
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

func main() {
	dir := flag.String("assets", "testdata/search-understanding", "annotation assets directory")
	out := flag.String("out", "", "optional JSON report path")
	flag.Parse()
	assets, err := searchrelevance.LoadUnderstandingAssets(*dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid understanding assets: %v\n", err)
		os.Exit(1)
	}
	cfg := searchrelevance.Config{Enabled: true, UnderstandingEnabled: true, DictionaryEnabled: true}
	report := searchrelevance.RunUnderstandingEval(assets, searchrelevance.DefaultDictionary(), cfg)
	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		os.Exit(1)
	}
	raw = append(raw, '\n')
	if *out != "" {
		if err := os.WriteFile(*out, raw, 0644); err != nil {
			fmt.Fprintln(os.Stderr, "cannot write report")
			os.Exit(1)
		}
	}
	fmt.Print(string(raw))
	if !report.AllPass {
		os.Exit(2)
	}
}
