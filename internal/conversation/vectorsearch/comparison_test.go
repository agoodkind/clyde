//go:build indexbench

package vectorsearch

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"goodkind.io/clyde/internal/conversation/staticembed"
	"goodkind.io/lm-semantic-search/embedding"
	"goodkind.io/lm-semantic-search/embedding/local"
	"goodkind.io/lm-semantic-search/indexmetrics"
)

type batchEncoder interface {
	EmbedBatch(context.Context, []string) (embedding.BatchResult, error)
}

// Compare function bodies with queries derived from their documentation.
// This measures a proxy for relevance, not human judgments.
func comparisonInputs(t *testing.T) ([]string, []string) {
	var docs, queries []string
	seen := map[string]bool{}
	for _, root := range filepath.SplitList(os.Getenv("INDEX_SOURCES")) {
		err := filepath.WalkDir(
			root,
			func(path string, entry os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") ||
					strings.HasSuffix(path, ".pb.go") {
					return nil
				}
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				set := token.NewFileSet()
				file, err := parser.ParseFile(set, path, data, parser.ParseComments)
				if err != nil {
					return err
				}
				for _, decl := range file.Decls {
					fn, ok := decl.(*ast.FuncDecl)
					if !ok || fn.Body == nil || fn.Doc == nil {
						continue
					}
					query := strings.TrimSpace(strings.TrimPrefix(fn.Doc.Text(), fn.Name.Name))
					body := string(
						data[set.Position(fn.Pos()).Offset:set.Position(fn.End()).Offset],
					)
					if len(query) < 25 || len(query) > 250 || len(body) < 100 || len(body) > 850 ||
						seen[body] ||
						seen[query] {
						continue
					}
					seen[query] = true
					seen[body] = true
					queries = append(queries, query)
					docs = append(docs, body)
				}
				return nil
			},
		)
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(docs) < 1000 {
		t.Fatalf("need 1000 documented functions, found %d", len(docs))
	}
	random := rand.New(rand.NewPCG(23, 31))
	random.Shuffle(
		len(docs),
		func(i, j int) { docs[i], docs[j] = docs[j], docs[i]; queries[i], queries[j] = queries[j], queries[i] },
	)
	return docs[:1000], queries[:200]
}

func TestIndexComparison(t *testing.T) {
	docs, queries := comparisonInputs(t)
	if path := os.Getenv("INDEX_FIXTURE"); path != "" {
		data, err := json.Marshal([][]string{docs, queries})
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{staticembed.ModelName, "bge-small", "embeddinggemma"} {
		t.Run(
			name,
			func(t *testing.T) {
				queries := slices.Clone(queries)
				var encoder batchEncoder
				start := time.Now()
				if name == staticembed.ModelName {
					m, err := staticembed.Load()
					if err != nil {
						t.Fatal(err)
					}
					encoder = staticEmbedder{model: m}
				} else {
					p, err := local.New(
						t.Context(),
						local.Options{Model: name, CacheRoot: os.Getenv("INDEX_CACHE")},
					)
					if err != nil {
						t.Fatal(err)
					}
					encoder = p
					model, err := local.Describe(name)
					if err != nil {
						t.Fatal(err)
					}

					for i := range queries {
						queries[i] = model.QueryPrefix + queries[i]
					}
				}
				encode := func(inputs []string) [][]float32 {
					var rows [][]float32
					for group := range slices.Chunk(inputs, 32) {
						result, err := encoder.EmbedBatch(t.Context(), group)
						if err != nil {
							t.Fatal(err)
						}
						if len(result.Skipped) > 0 || len(result.Vectors) != len(group) {
							t.Fatal("incomplete batch")
						}
						rows = append(rows, result.Vectors...)
					}
					return rows
				}
				encode(docs[:1])
				t.Logf("cold=%s", time.Since(start))
				if os.Getenv("INDEX_MATRIX") == "1" {
					for _, width := range []int{1, 8, 32} {
						for _, workers := range []int{1, 3} {
							times := make([]time.Duration, 5)
							var before, after syscall.Rusage
							if err := syscall.Getrusage(syscall.RUSAGE_SELF, &before); err != nil {
								t.Fatal(err)
							}
							for trial := range times {
								started := time.Now()
								var group sync.WaitGroup
								for worker := range workers {
									group.Go(func() {
										for offset := worker * width; offset < 96; offset += workers * width {
											r, err := encoder.EmbedBatch(
												t.Context(),
												docs[offset:offset+width],
											)
											if err != nil || len(r.Skipped) > 0 ||
												len(r.Vectors) != width {
												t.Errorf("batch %d: %v", offset, err)
												return
											}
										}
									})
								}
								group.Wait()
								times[trial] = time.Since(started)
							}
							if err := syscall.Getrusage(syscall.RUSAGE_SELF, &after); err != nil {
								t.Fatal(err)
							}
							slices.Sort(times)
							cpu := time.Duration(
								after.Utime.Nano() + after.Stime.Nano() - before.Utime.Nano() - before.Stime.Nano(),
							)
							t.Logf(
								"96 inputs batch=%d workers=%d median=%s p95=%s cpu=%s maxrss=%d",
								width,
								workers,
								times[2],
								times[4],
								cpu,
								after.Maxrss,
							)
						}
					}
					t.Log(indexmetrics.Snapshot())
					return
				}
				start = time.Now()
				baseline := map[string]int64{}
				for _, m := range indexmetrics.Snapshot() {
					baseline[m.Name] = m.Value
				}
				vectors := encode(docs)
				t.Logf("docs=%d duration=%s", len(vectors), time.Since(start))
				for _, m := range indexmetrics.Snapshot() {
					if strings.HasSuffix(m.Name, "duration_ns_total") {
						t.Log(m.Name, time.Duration(m.Value-baseline[m.Name]))
					}
				}
				hits := 0
				var reciprocal, discount float64
				for i, q := range encode(queries) {
					score := func(v []float32) float64 {
						var dot, norm float64
						for k, x := range v {
							dot += float64(x * q[k])
							norm += float64(x * x)
						}
						return dot / math.Sqrt(norm)
					}
					target := score(vectors[i])
					rank := 1
					for j, v := range vectors {
						if s := score(v); s > target || s == target && j < i {
							rank++
						}
					}
					if rank <= 5 {
						hits++
					}
					reciprocal += 1 / float64(rank)
					if rank <= 10 {
						discount += 1 / math.Log2(float64(rank+1))
					}
				}
				t.Logf(
					"hits=%d/%d MRR=%.4f NDCG10=%.4f",
					hits,
					len(queries),
					reciprocal/float64(len(queries)),
					discount/float64(len(queries)),
				)
			},
		)
	}
}
