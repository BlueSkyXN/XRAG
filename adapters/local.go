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
	filtered                   atomic.Pointer[localIndex]
}

func (l *Local) Epoch(ctx context.Context) (int64, error) { return 0, ctx.Err() }
func (l *Local) Read(ctx context.Context, r core.Ref) (core.Document, *core.Chunk, string, error) {
	return l.BatchReader()(ctx, r)
}

// BatchReader 只在同一批按序回读中共享目录快照，下一次调用重新检查文件变化。
func (l *Local) BatchReader() core.ReferenceReader {
	lookup := l.batchDocuments()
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
		d, err := lookup(ctx, r.Path)
		if err != nil {
			return core.Document{}, nil, "", err
		}
		if d.FileHash != r.FileHash || d.Edition != r.Edition {
			return core.Document{}, nil, "", core.Err("SCOPE_CHANGED", "local file changed; start a new query", 409)
		}
		d = localDocumentCopy(d)
		if r.ChunkID == "" {
			return d, nil, "current", nil
		}
		for _, c := range d.Chunks {
			if c.ID == r.ChunkID {
				return d, &c, "current", nil
			}
		}
		return core.Document{}, nil, "", core.Err("REF_GONE", "local chunk no longer exists", 410)
	}
}
func (l *Local) ValidateView(ctx context.Context, old core.View) error {
	lookup := l.batchDocuments()
	for _, d := range old.Documents {
		now, err := lookup(ctx, d.Path)
		if err != nil && core.AsError(err).Code != "REF_GONE" {
			return err
		}
		if err != nil || now.FileHash != d.FileHash || now.Edition != d.Edition {
			return core.Err("SCOPE_CHANGED", "saved local scope has changed", 409)
		}
	}
	return ctx.Err()
}
func (l *Local) Lexical(ctx context.Context, v core.View, q string) ([]core.Ranked, error) {
	terms := core.Unique(localTerms(q, true))
	if len(terms) == 0 {
		return nil, core.Err("INVALID_ARGUMENT", "empty query", 400)
	}
	out := []core.Ranked{}
	index := l.cachedIndex()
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
	terms := core.Unique(localTerms(core.StripQuestion(q), true))
	if len(terms) == 0 {
		terms = core.Unique(localTerms(q, true))
	}
	if len(terms) == 0 {
		return nil, core.Err("INVALID_ARGUMENT", "empty query", 400)
	}
	if len(terms) > 48 {
		terms = terms[:48]
	}
	primary := len(terms)
	terms = append(terms, core.HanSupportTerms(terms)...)
	type candidate struct {
		id    string
		words *localWords
	}
	candidates := []candidate{}
	df := make([]int, len(terms))
	totalLength, count := 0, 0
	index := l.cachedIndex()
	for _, d := range v.Documents {
		for _, c := range d.Chunks {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			words := index.frequencies(c)
			count++
			totalLength += words.length
			matched := false
			for i, term := range terms {
				if words.counts[term] > 0 {
					matched = matched || i < primary
					df[i]++
				}
			}
			if matched {
				candidates = append(candidates, candidate{c.ID, words})
			}
		}
	}
	window := core.RankWindow{Limit: 500}
	if len(candidates) == 0 {
		return []core.Ranked{}, nil
	}
	avgLength := float64(totalLength) / float64(count)
	const k1, b = 1.2, 0.75
	idf := make([]float64, len(terms))
	for i, n := range df {
		idf[i] = math.Log(1 + (float64(count-n)+0.5)/(float64(n)+0.5))
		if i >= primary {
			// 同词常有相隔的写法。单字只提供较弱的辅助信号，不能替代原双字词。
			idf[i] *= 0.2
		}
	}
	for _, c := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		score := 0.0
		norm := k1 * (1 - b + b*float64(c.words.length)/avgLength)
		// 按查询顺序累加，避免 map 迭代次序影响浮点分数及并列排序。
		for i, term := range terms {
			tf := float64(c.words.counts[term])
			if tf == 0 {
				continue
			}
			score += idf[i] * tf * (k1 + 1) / (tf + norm)
		}
		window.Add(core.Ranked{ID: c.id, Score: score})
	}
	return window.Sorted(), nil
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
