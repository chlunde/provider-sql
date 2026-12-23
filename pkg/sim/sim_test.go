//go:build simtest

package sim

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/go-logr/logr"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
)

const out = "out" // Results in out/<scenario>/<world>-<label>.json survive branch changes.

func TestMain(m *testing.M) {
	ctrllog.SetLogger(logr.Discard())
	code := m.Run()
	if code == 0 && os.Getenv("SIM_TABLE") != "" {
		for _, sc := range selected() {
			table(sc)
		}
	}
	os.Exit(code)
}

func selected() []scenario {
	names := strings.Fields(os.Getenv("SIM_SCEN"))
	if len(names) == 0 {
		return scenarios
	}
	var found []scenario
	for _, n := range names {
		i := slices.IndexFunc(scenarios, func(sc scenario) bool { return sc.name == n })
		if i < 0 {
			fmt.Fprintf(os.Stderr, "unknown scenario %q. Run ./sim list to see scenario names\n", n)
			os.Exit(2)
		}
		found = append(found, scenarios[i])
	}
	return found
}

// TestSimulated runs the scenarios in virtual time for ./sim run.
func TestSimulated(t *testing.T) {
	for _, sc := range selected() {
		t.Run(sc.name, func(t *testing.T) {
			t.Parallel()
			name := pgName + "-" + sc.name
			t.Cleanup(func() { removePostgres(name) })
			if err := startPostgres(t.Context(), name, "127.0.0.1::5432"); err != nil {
				t.Fatal(err)
			}
			port, err := publishedPort(t.Context(), name)
			if err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				rec := newRecord()
				save(t, sc, "sim", play(t, sc, newSimulated(t.Context(), rec, port), rec))
			})
		})
	}
}

// TestKind runs the scenarios in real time for ./sim kind.
func TestKind(t *testing.T) {
	if os.Getenv("SIM_KIND") == "" {
		t.Skip("run ./sim kind to test on kind")
	}
	for _, sc := range selected() {
		t.Run(sc.name, func(t *testing.T) {
			log := filepath.Join(out, sc.name, "kind-provider.log")
			_ = os.MkdirAll(filepath.Dir(log), 0o755)
			_ = os.Remove(log)
			rec := newRecord()
			w, err := newKind(t.Context(), rec, t.TempDir(), log)
			if err != nil {
				t.Fatal(err)
			}
			save(t, sc, "kind", play(t, sc, w, rec))
		})
	}
}

func save(t *testing.T, sc scenario, world string, S map[string]float64) {
	if os.Getenv("SIM_TABLE") == "" {
		return
	}
	label := strings.ReplaceAll(os.Getenv("SIM_LABEL"), "/", "_")
	f := filepath.Join(out, sc.name, world+"-"+label+".json")
	b, _ := json.MarshalIndent(S, "", " ")
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// table compares saved results for a scenario. It hides rows with no
// nonzero values.
func table(sc scenario) {
	files, _ := filepath.Glob(filepath.Join(out, sc.name, "*.json"))
	fmt.Printf("\n%s: %s\n\n| metric |", sc.name, sc.asks)
	runs, keys := make([]map[string]float64, len(files)), map[string]bool{}
	for i, f := range files {
		fmt.Printf(" %s |", strings.TrimSuffix(filepath.Base(f), ".json"))
		b, _ := os.ReadFile(f)
		_ = json.Unmarshal(b, &runs[i])
		for k, v := range runs[i] {
			keys[k] = keys[k] || v != 0
		}
	}
	fmt.Println("\n|---|" + strings.Repeat("---|", len(files)))
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		if !keys[k] {
			continue
		}
		fmt.Printf("| %s |", k)
		for _, r := range runs {
			if v, ok := r[k]; ok {
				fmt.Printf(" %.4g |", v)
			} else {
				fmt.Print(" - |")
			}
		}
		fmt.Println()
	}
}
