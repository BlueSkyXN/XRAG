package adapters

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync/atomic"

	"github.com/BlueSkyXN/XRAG/core"
)

type Local struct {
	Root, Origin, KB, CacheDir string
	index                      atomic.Pointer[localIndex]
}

func (l *Local) Epoch(ctx context.Context) (int64, error) { return 0, ctx.Err() }
func (l *Local) Read(ctx context.Context, r core.Ref) (core.Document, *core.Chunk, string, error) {
	return l.BatchReader()(ctx, r)
}

// BatchReader 只在同一批按序回读中共享目录快照，下一次调用重新检查文件变化。
func (l *Local) BatchReader() core.ReferenceReader {
	var view *core.View
	return func(ctx context.Context, r core.Ref) (core.Document, *core.Chunk, string, error) {
		d := core.Document{}
		if r.Origin != l.Origin {
			return d, nil, "", core.Err("REF_ORIGIN_MISMATCH", "choose the original local profile", 409)
		}
		if _, e := core.CleanPath(r.Path); e != nil {
			return d, nil, "", e
		}
		if r.KB != l.KB {
			return d, nil, "", core.Err("PERMISSION_DENIED", "local profile has a different KB namespace", 403)
		}
		if view == nil {
			v, err := l.Snapshot(ctx, []string{r.KB})
			if err != nil {
				return d, nil, "", err
			}
			view = &v
		}
		return localReference(*view, r)
	}
}

func localReference(view core.View, r core.Ref) (core.Document, *core.Chunk, string, error) {
	for _, d := range view.Documents {
		if d.Path != r.Path {
			continue
		}
		if d.FileHash != r.FileHash || d.Edition != r.Edition {
			return d, nil, "", core.Err("SCOPE_CHANGED", "local file changed; start a new query", 409)
		}
		if r.ChunkID == "" {
			return d, nil, "current", nil
		}
		for _, c := range d.Chunks {
			if c.ID == r.ChunkID {
				return d, &c, "current", nil
			}
		}
	}
	return core.Document{}, nil, "", core.Err("REF_GONE", "local file/chunk no longer exists", 410)
}
func (l *Local) ValidateView(ctx context.Context, old core.View) error {
	now, e := l.Snapshot(ctx, []string{l.KB})
	if e != nil {
		return e
	}
	hashes := map[string]string{}
	for _, d := range now.Documents {
		hashes[d.Path] = d.FileHash
	}
	for _, d := range old.Documents {
		if hashes[d.Path] != d.FileHash {
			return core.Err("SCOPE_CHANGED", "saved local scope has changed", 409)
		}
	}
	return nil
}
func (l *Local) Lexical(ctx context.Context, v core.View, q string) ([]core.Ranked, error) {
	terms := core.Unique(core.Terms(q, true))
	if len(terms) == 0 {
		return nil, core.Err("INVALID_ARGUMENT", "empty query", 400)
	}
	out := []core.Ranked{}
	index := l.index.Load()
	for _, d := range v.Documents {
		for _, c := range d.Chunks {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			have := index.frequencies(c).counts
			ok := true
			score := 0.
			for _, t := range terms {
				if have[t] == 0 {
					ok = false
					break
				}
				score += float64(have[t])
			}
			if ok {
				out = append(out, core.Ranked{ID: c.ID, Score: score})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score == out[j].Score {
			return out[i].ID < out[j].ID
		}
		return out[i].Score > out[j].Score
	})
	return out, nil
}

// RelaxedLexical 对问句做 OR 召回，以 BM25 排序后保留前 500 个候选。
func (l *Local) RelaxedLexical(ctx context.Context, v core.View, q string) ([]core.Ranked, error) {
	terms := core.Unique(core.Terms(core.StripQuestion(q), true))
	if len(terms) == 0 {
		terms = core.Unique(core.Terms(q, true))
	}
	if len(terms) == 0 {
		return nil, core.Err("INVALID_ARGUMENT", "empty query", 400)
	}
	if len(terms) > 48 {
		terms = terms[:48]
	}
	type candidate struct {
		id          string
		length      int
		frequencies map[string]int
	}
	candidates := []candidate{}
	df := map[string]int{}
	totalLength, count := 0, 0
	index := l.index.Load()
	for _, d := range v.Documents {
		for _, c := range d.Chunks {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			words := index.frequencies(c)
			count++
			totalLength += words.length
			matches := map[string]int{}
			for _, term := range terms {
				if n := words.counts[term]; n > 0 {
					matches[term] = n
					df[term]++
				}
			}
			if len(matches) > 0 {
				candidates = append(candidates, candidate{c.ID, words.length, matches})
			}
		}
	}
	out := []core.Ranked{}
	if len(candidates) == 0 {
		return out, nil
	}
	avgLength := float64(totalLength) / float64(count)
	const k1, b = 1.2, 0.75
	for _, c := range candidates {
		score := 0.0
		// 按查询顺序累加，避免 map 迭代次序影响浮点分数及并列排序。
		for _, term := range terms {
			tf := float64(c.frequencies[term])
			if tf == 0 {
				continue
			}
			idf := math.Log(1 + (float64(count-df[term])+0.5)/(float64(df[term])+0.5))
			score += idf * tf * (k1 + 1) / (tf + k1*(1-b+b*float64(c.length)/avgLength))
		}
		out = append(out, core.Ranked{ID: c.id, Score: score})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score == out[j].Score {
			return out[i].ID < out[j].ID
		}
		return out[i].Score > out[j].Score
	})
	if len(out) > 500 {
		out = out[:500]
	}
	return out, nil
}
func (l *Local) PutCache(ctx context.Context, id string, c core.Cache) error {
	if e := os.MkdirAll(l.CacheDir, 0700); e != nil {
		return e
	}
	p := filepath.Join(l.CacheDir, core.Hash(id)+".json")
	tmp := p + "." + core.ID("") + ".tmp"
	if e := os.WriteFile(tmp, []byte(core.JSON(c)), 0600); e != nil {
		return e
	}
	return os.Rename(tmp, p)
}
func (l *Local) GetCache(ctx context.Context, id string) (core.Cache, error) {
	c := core.Cache{}
	b, e := os.ReadFile(filepath.Join(l.CacheDir, core.Hash(id)+".json"))
	if e != nil {
		return c, core.Err("RESULT_EXPIRED", "local result not found", 410)
	}
	e = json.Unmarshal(b, &c)
	return c, e
}
