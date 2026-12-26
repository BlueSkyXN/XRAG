package build

import (
	"context"
	"encoding/json"
	"sort"
	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/store"
)

func (b *Builder) ForKB(ctx context.Context, kb string) (*Builder, error) {
	return b.resolveKB(ctx, kb, true)
}

// ForQuery resolves the settings used by read-only work: retrieval, investigations and
// image description. Parser and extractor plugins are bound exactly as in ForKB when
// registered; a missing plugin only blocks builds, which resolve through ForKB and
// still report it.
func (b *Builder) ForQuery(ctx context.Context, kb string) (*Builder, error) {
	return b.resolveKB(ctx, kb, false)
}

func (b *Builder) resolveKB(ctx context.Context, kb string, requirePlugins bool) (*Builder, error) {
	k, e := b.Store.KBSettings(ctx, kb)
	if e != nil {
		return nil, e
	}
	c := *b
	c.Options = k
	if k.Providers != nil {
		c.Config = *k.Providers
		c.Config.ParserCommand = b.Config.ParserCommand
		c.Config.ParserRevision = b.Config.ParserRevision
		c.Config.Extractor = b.Config.Extractor
		c.Config.ExtractorRevision = b.Config.ExtractorRevision
	}
	if core.JSON(k.Graph) != "{}" {
		c.Config.Graph = k.Graph
	}
	if c.Config.Graph.Mode == "llm" && c.Config.Graph.Model == nil {
		c.Config.Graph.Model = c.Config.Chat
	}
	if k.ParserPlugin != "" {
		p, ok := b.Config.Plugins[k.ParserPlugin]
		if ok && p.Kind == "parser" {
			c.Options.Parser = "commonmark"
			c.Config.ParserCommand = p.Command
			c.Config.ParserRevision = p.Version
		} else if requirePlugins {
			return nil, core.Err("CAPABILITY_UNAVAILABLE", "registered parser plugin not found", 422)
		}
	}
	if c.Config.Graph.Plugin != "" {
		p, ok := b.Config.Plugins[c.Config.Graph.Plugin]
		if ok && p.Kind == "extractor" {
			c.Config.Extractor = p.Command
			c.Config.ExtractorRevision = p.Version
			c.Config.Graph.Mode = "plugin"
		} else if requirePlugins {
			return nil, core.Err("CAPABILITY_UNAVAILABLE", "registered extractor plugin not found", 422)
		}
	}
	return &c, nil
}
func (b *Builder) MeterContext(ctx context.Context, kb, run, owner string) context.Context {
	return adapters.WithMeter(ctx, &store.Meter{Store: b.Store, KB: kb, Run: run, Owner: owner, Policy: b.Options.Budget})
}

type kbResolver func(context.Context, string) (KBQueryConfig, error)

type assembledSemantic struct{ Assembly *QueryAssembly }

func (s assembledSemantic) CompactSemantic() {}
func (s assembledSemantic) Label() string    { return "per_kb_model" }
func (s assembledSemantic) Search(ctx context.Context, v core.View, q string) ([]core.Ranked, error) {
	return searchScopedSemantic(ctx, s.Assembly.Store, s.Assembly.resolveKB, v, q)
}

type scopedSemantic struct{ Builder *Builder }

func (s scopedSemantic) CompactSemantic() {}
func (s scopedSemantic) Label() string    { return "per_kb_model" }
func (s scopedSemantic) Search(ctx context.Context, v core.View, q string) ([]core.Ranked, error) {
	return searchScopedSemantic(ctx, s.Builder.Store, s.Builder.QueryAssembler().ResolveKB, v, q)
}

func (a *QueryAssembly) resolveKB(ctx context.Context, kb string) (KBQueryConfig, error) {
	if cfg, ok := a.ConfigFor(kb); ok {
		return cfg, nil
	}
	return (&QueryAssembler{Store: a.Store, Defaults: a.Defaults}).ResolveKB(ctx, kb)
}

func failureReasonFromError(err error) string {
	switch core.AsError(err).Code {
	case "BUDGET_EXCEEDED":
		return "budget_exceeded"
	case "CREDENTIAL_UNAVAILABLE":
		return "credential_unavailable"
	case "MODEL_MISMATCH":
		return "model_mismatch"
	case "CAPABILITY_UNAVAILABLE":
		return "not_configured"
	default:
		return "backend_error"
	}
}

func searchScopedSemantic(ctx context.Context, st *store.Store, resolve kbResolver, v core.View, q string) ([]core.Ranked, error) {
	obs := core.ObserverFromContext(ctx)
	groups := map[string]core.View{}
	cfgs := map[string]adapters.Config{}
	collections := map[string]map[string]string{}
	hasDocs := map[string]bool{}
	hasVectors := map[string]bool{}
	seenKBs := map[string]bool{}
	if obs != nil {
		for _, kb := range obs.KBs() {
			seenKBs[kb] = true
		}
	}
	for _, d := range v.Documents {
		seenKBs[d.KB] = true
		if len(d.Chunks) > 0 {
			hasDocs[d.KB] = true
		}
		byGen := map[string][]core.Chunk{}
		for _, c := range d.Chunks {
			if c.VectorState == "failed" || c.Generation == "" {
				continue
			}
			byGen[c.Generation] = append(byGen[c.Generation], c)
		}
		for g, ch := range byGen {
			hasVectors[d.KB] = true
			key := d.KB + ":" + g
			// 同一查询内，每个库的同一模型代际只读取一次配置。物理集合仍逐文件版核对。
			cfg, found := cfgs[key]
			if !found {
				var e error
				cfg, e = st.Generation(ctx, d.KB, g)
				if e != nil {
					qcfg, er := resolve(ctx, d.KB)
					if er != nil {
						if obs != nil {
							obs.RecordRoute(d.KB, core.RouteExecution{Route: "semantic", Status: core.ExecStatusFailed, Reason: failureReasonFromError(er), Code: core.AsError(er).Code})
						}
						return nil, er
					}
					cfg = qcfg.AsAdapterConfig()
				}
				if cfg.Embedding == nil || cfg.Embedding.SemanticID() != g {
					if e == nil {
						e = core.Err("MODEL_MISMATCH", "stored embedding descriptor does not match the active generation", 409)
					}
					if obs != nil {
						obs.RecordRoute(d.KB, core.RouteExecution{Route: "semantic", Status: core.ExecStatusFailed, Reason: failureReasonFromError(e), Code: core.AsError(e).Code})
					}
					return nil, e
				}
				cfgs[key] = cfg
			}
			if cfg.Qdrant != nil {
				physical, err := st.VectorCollection(ctx, d.Edition, cfg)
				if err != nil {
					if obs != nil {
						obs.RecordRoute(d.KB, core.RouteExecution{Route: "semantic", Status: core.ExecStatusFailed, Reason: failureReasonFromError(err), Code: core.AsError(err).Code})
					}
					return nil, err
				}
				if collections[key] == nil {
					collections[key] = map[string]string{}
				}
				collections[key][d.Edition] = physical
			}
			vv := groups[key]
			vv.Origin = v.Origin
			vv.Compact = v.Compact
			vv.Mode = v.Mode
			vv.At = v.At
			vv.Epoch = v.Epoch
			dd := d
			dd.Chunks = ch
			vv.Documents = append(vv.Documents, dd)
			groups[key] = vv
		}
	}
	if obs != nil {
		sortedKBs := make([]string, 0, len(seenKBs))
		for kb := range seenKBs {
			sortedKBs = append(sortedKBs, kb)
		}
		sort.Strings(sortedKBs)
		for _, kb := range sortedKBs {
			if hasVectors[kb] {
				continue
			}
			qcfg, er := resolve(ctx, kb)
			if er == nil && !qcfg.HasEmbedding() {
				obs.RecordRoute(kb, core.RouteExecution{Route: "semantic", Status: core.ExecStatusSkipped, Reason: "not_configured"})
			} else if len(groups) == 0 {
				reason := "no_vector_projection"
				if !hasDocs[kb] {
					reason = "no_candidates"
				}
				obs.RecordRoute(kb, core.RouteExecution{Route: "semantic", Status: core.ExecStatusFailed, Reason: reason, Code: "CAPABILITY_UNAVAILABLE"})
			} else if !hasDocs[kb] {
				obs.RecordRoute(kb, core.RouteExecution{Route: "semantic", Status: core.ExecStatusSkipped, Reason: "no_candidates"})
			} else {
				obs.RecordRoute(kb, core.RouteExecution{Route: "semantic", Status: core.ExecStatusSkipped, Reason: "no_vector_projection"})
			}
		}
	}
	if len(groups) == 0 {
		return nil, core.Err("CAPABILITY_UNAVAILABLE", "selected knowledge has no usable vector projection", 422)
	}
	keys := []string{}
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := []core.Ranked{}
	kbCounts := map[string]int{}
	kbDone := map[string]bool{}
	for idx, key := range keys {
		vv := groups[key]
		kb := vv.Documents[0].KB
		cfg := cfgs[key]
		qcfg, e := resolve(ctx, kb)
		if e != nil {
			if obs != nil {
				obs.RecordRoute(kb, core.RouteExecution{Route: "semantic", Status: core.ExecStatusFailed, Reason: failureReasonFromError(e), Code: core.AsError(e).Code})
				recordRemainingSemanticSkipped(obs, groups, keys[idx+1:], kbDone)
			}
			return nil, e
		}
		// The run context, if already metered (build/eval), is kept across individual subqueries.
		callCtx := ctx
		if !adapters.HasMeter(ctx) {
			callCtx = qcfg.MeterContext(ctx, st, adapters.RequestID(ctx), "query")
		}
		var sem core.Semantic = &adapters.ExactSemantic{Embed: &adapters.Embedder{Config: *cfg.Embedding}}
		if cfg.Qdrant != nil {
			sem = &adapters.Qdrant{Endpoint: *cfg.Qdrant, Embed: &adapters.Embedder{Config: *cfg.Embedding}, Origin: v.Origin, Collections: collections[key]}
		}
		var rs []core.Ranked
		if vv.Compact && cfg.Qdrant == nil {
			vec, _, er := (&adapters.Embedder{Config: *cfg.Embedding}).Embed(callCtx, []string{q}, true)
			if er != nil {
				if obs != nil {
					obs.RecordRoute(kb, core.RouteExecution{Route: "semantic", Status: core.ExecStatusFailed, Reason: failureReasonFromError(er), Code: core.AsError(er).Code})
					recordRemainingSemanticSkipped(obs, groups, keys[idx+1:], kbDone)
				}
				return nil, er
			}
			rs, e = st.VectorTop(ctx, vv, vec[0], 200)
		} else {
			rs, e = sem.Search(callCtx, vv, q)
		}
		if e != nil {
			if obs != nil {
				obs.RecordRoute(kb, core.RouteExecution{Route: "semantic", Status: core.ExecStatusFailed, Reason: failureReasonFromError(e), Code: core.AsError(e).Code})
				recordRemainingSemanticSkipped(obs, groups, keys[idx+1:], kbDone)
			}
			return nil, e
		}
		kbCounts[kb] += len(rs)
		kbDone[kb] = true
		if obs != nil {
			obs.RecordRoute(kb, core.RouteExecution{Route: "semantic", Status: core.ExecStatusExecuted, Count: core.IntPtr(kbCounts[kb])})
		}
		// Different embedding models have incomparable scores. Use rank contributions, not raw cosine addition.
		for i, r := range rs {
			r.Score = 1 / (60 + float64(i+1))
			out = append(out, r)
		}
	}
	adapters.SortRanks(out)
	if len(out) > 200 {
		out = out[:200]
	}
	return out, nil
}

func recordRemainingSemanticSkipped(obs *core.ExecutionObserver, groups map[string]core.View, remainingKeys []string, kbDone map[string]bool) {
	if obs == nil {
		return
	}
	for _, remKey := range remainingKeys {
		remKB := groups[remKey].Documents[0].KB
		if !kbDone[remKB] && !obs.HasRoute(remKB, "semantic") {
			obs.RecordRoute(remKB, core.RouteExecution{Route: "semantic", Status: core.ExecStatusSkipped, Reason: "aborted_after_sibling_failure"})
		}
	}
}

type scopedGraph struct{ Builder *Builder }

func (g scopedGraph) Supports(ctx context.Context, v core.View) ([]core.Support, error) {
	groups := map[string]core.View{}
	endpoints := map[string]*adapters.NeoConfig{}
	out := []core.Support{}
	for _, d := range v.Documents {
		binding, _, _, err := g.Builder.Store.ProjectionBinding(ctx, d.Edition)
		if err != nil && core.AsError(err).Code != "NOT_FOUND" {
			return nil, err
		}
		if err != nil || binding.Neo4j == nil {
			out = append(out, d.Supports...)
			continue
		}
		key := core.Hash(binding.Neo4j)
		vv := groups[key]
		vv.Origin = v.Origin
		vv.Documents = append(vv.Documents, d)
		groups[key] = vv
		endpoints[key] = binding.Neo4j
	}
	for key, vv := range groups {
		n := adapters.Neo4j{Config: *endpoints[key], Origin: v.Origin}
		ss, err := n.Supports(ctx, vv)
		if err != nil {
			return nil, err
		}
		out = append(out, ss...)
	}
	return out, nil
}

type assembledRerank struct{ Assembly *QueryAssembly }

func (r assembledRerank) Rank(ctx context.Context, q string, items []core.Item) ([]core.Item, error) {
	return rankScopedRerank(ctx, r.Assembly.Store, r.Assembly.resolveKB, q, items)
}

type scopedRerank struct{ Builder *Builder }

func (r scopedRerank) Rank(ctx context.Context, q string, items []core.Item) ([]core.Item, error) {
	return rankScopedRerank(ctx, r.Builder.Store, r.Builder.QueryAssembler().ResolveKB, q, items)
}

type resolvedRerankGroup struct {
	kb     string
	qcfg   KBQueryConfig
	config adapters.Endpoint
	items  []core.Item
}

func rankScopedRerank(ctx context.Context, st *store.Store, resolve kbResolver, q string, items []core.Item) ([]core.Item, error) {
	obs := core.ObserverFromContext(ctx)
	groups := map[string][]core.Item{}
	for _, it := range items {
		kb := it.KB
		if it.External != nil && it.External.BindingKB != "" {
			kb = it.External.BindingKB
		}
		groups[kb] = append(groups[kb], it)
	}
	kbs := make([]string, 0, len(groups))
	for kb := range groups {
		kbs = append(kbs, kb)
	}
	sort.Strings(kbs)
	if obs != nil {
		for _, kb := range obs.KBs() {
			if len(groups[kb]) == 0 {
				obs.RecordRoute(kb, core.RouteExecution{Route: "rerank", Status: core.ExecStatusSkipped, Reason: "no_candidates"})
			}
		}
	}
	resolved := make([]resolvedRerankGroup, 0, len(kbs))
	for _, kb := range kbs {
		qcfg, e := resolve(ctx, kb)
		if e != nil {
			if obs != nil {
				obs.RecordRoute(kb, core.RouteExecution{Route: "rerank", Status: core.ExecStatusFailed, Reason: failureReasonFromError(e), Code: core.AsError(e).Code})
				for _, other := range kbs {
					if other != kb && !obs.HasRoute(other, "rerank") {
						obs.RecordRoute(other, core.RouteExecution{Route: "rerank", Status: core.ExecStatusSkipped, Reason: "preflight_aborted"})
					}
				}
			}
			return nil, e
		}
		if qcfg.Rerank == nil || qcfg.Rerank.URL == "" {
			err := core.Err("CAPABILITY_UNAVAILABLE", "reranker is not configured for "+kb, 422)
			if obs != nil {
				obs.RecordRoute(kb, core.RouteExecution{Route: "rerank", Status: core.ExecStatusFailed, Reason: "not_configured", Code: "CAPABILITY_UNAVAILABLE"})
				for _, other := range kbs {
					if other != kb && !obs.HasRoute(other, "rerank") {
						obs.RecordRoute(other, core.RouteExecution{Route: "rerank", Status: core.ExecStatusSkipped, Reason: "preflight_aborted"})
					}
				}
			}
			return nil, err
		}
		resolved = append(resolved, resolvedRerankGroup{
			kb:     kb,
			qcfg:   qcfg,
			config: *qcfg.Rerank,
			items:  groups[kb],
		})
	}
	for _, g := range resolved {
		if _, e := adapters.Auth(g.config.Key); e != nil {
			if obs != nil {
				obs.RecordRoute(g.kb, core.RouteExecution{Route: "rerank", Status: core.ExecStatusFailed, Reason: "credential_unavailable", Code: core.AsError(e).Code})
				for _, other := range resolved {
					if other.kb != g.kb && !obs.HasRoute(other.kb, "rerank") {
						obs.RecordRoute(other.kb, core.RouteExecution{Route: "rerank", Status: core.ExecStatusSkipped, Reason: "preflight_aborted"})
					}
				}
			}
			return nil, e
		}
	}
	out := []core.Item{}
	for idx, g := range resolved {
		cctx := ctx
		if !adapters.HasMeter(ctx) {
			cctx = g.qcfg.MeterContext(ctx, st, adapters.RequestID(ctx), "query")
		}
		rr := adapters.Reranker{Config: g.config}
		ranked, e := rr.Rank(cctx, q, g.items)
		if e != nil {
			if obs != nil {
				obs.RecordRoute(g.kb, core.RouteExecution{Route: "rerank", Status: core.ExecStatusFailed, Reason: failureReasonFromError(e), Code: core.AsError(e).Code})
				for _, rem := range resolved[idx+1:] {
					if !obs.HasRoute(rem.kb, "rerank") {
						obs.RecordRoute(rem.kb, core.RouteExecution{Route: "rerank", Status: core.ExecStatusSkipped, Reason: "aborted_after_sibling_failure"})
					}
				}
			}
			return nil, e
		}
		if obs != nil {
			obs.RecordRoute(g.kb, core.RouteExecution{Route: "rerank", Status: core.ExecStatusExecuted, Count: core.IntPtr(len(ranked))})
		}
		for i, it := range ranked {
			it.Score = 1 / (60 + float64(i+1))
			it.Ranking = "rerank_rank_fusion"
			out = append(out, it)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Score == out[j].Score {
			return out[i].Ref < out[j].Ref
		}
		return out[i].Score > out[j].Score
	})
	return out, nil
}

type assembledExternal struct{ Assembly *QueryAssembly }

func (s assembledExternal) CheckExternal(ctx context.Context, kbs []string) error {
	return checkExternal(ctx, s.Assembly.resolveKB, kbs)
}

func (s assembledExternal) SearchExternal(ctx context.Context, q core.Request) ([]core.Item, error) {
	return searchScopedExternal(ctx, s.Assembly.resolveKB, q)
}
func (s assembledExternal) ReadExternal(ctx context.Context, r core.ExternalReference) (any, error) {
	res, err := s.ReadExternalRange(ctx, r, core.Request{Kbs: s.Assembly.KBs, Length: 100000})
	return res.Data, err
}
func (s assembledExternal) ReadExternalRange(ctx context.Context, r core.ExternalReference, q core.Request) (core.Response, error) {
	return readScopedExternal(ctx, s.Assembly.Store, s.Assembly.resolveKB, r, q)
}

type scopedExternal struct{ Builder *Builder }

func (s scopedExternal) CheckExternal(ctx context.Context, kbs []string) error {
	return checkExternal(ctx, s.Builder.QueryAssembler().ResolveKB, kbs)
}

func (s scopedExternal) SearchExternal(ctx context.Context, q core.Request) ([]core.Item, error) {
	return searchScopedExternal(ctx, s.Builder.QueryAssembler().ResolveKB, q)
}
func (s scopedExternal) ReadExternal(ctx context.Context, r core.ExternalReference) (any, error) {
	res, err := s.ReadExternalRange(ctx, r, core.Request{Length: 100000})
	return res.Data, err
}
func (s scopedExternal) ReadExternalRange(ctx context.Context, r core.ExternalReference, q core.Request) (core.Response, error) {
	return readScopedExternal(ctx, s.Builder.Store, s.Builder.QueryAssembler().ResolveKB, r, q)
}

func externalConfigsForKBs(ctx context.Context, resolve kbResolver, kbs []string) ([]adapters.ExternalConfig, map[string]KBQueryConfig, error) {
	out := []adapters.ExternalConfig{}
	byKB := make(map[string]KBQueryConfig, len(kbs))
	seen := map[string]string{}
	for _, kb := range kbs {
		qcfg, e := resolve(ctx, kb)
		if e != nil {
			return nil, nil, e
		}
		byKB[kb] = qcfg
		for _, p := range qcfg.External {
			if p.Disabled {
				continue
			}
			if old, ok := seen[p.ID]; ok {
				if old != p.Revision() {
					return nil, nil, core.Err("VERSION_CONFLICT", "external provider ID has different KB bindings", 409)
				}
				continue
			}
			seen[p.ID] = p.Revision()
			out = append(out, p)
		}
	}
	return out, byKB, nil
}

func checkExternal(ctx context.Context, resolve kbResolver, kbs []string) error {
	ps, _, err := externalConfigsForKBs(ctx, resolve, kbs)
	if err == nil && len(ps) == 0 {
		return core.Err("CAPABILITY_UNAVAILABLE", "no external providers for selected KBs", 422)
	}
	return err
}

func searchScopedExternal(ctx context.Context, resolve kbResolver, q core.Request) ([]core.Item, error) {
	obs := core.ObserverFromContext(ctx)
	ps, byKB, e := externalConfigsForKBs(ctx, resolve, q.Kbs)
	if e != nil {
		if obs != nil {
			for _, kb := range core.Unique(q.Kbs) {
				obs.RecordRoute(kb, core.RouteExecution{Route: "external", Status: core.ExecStatusFailed, Reason: failureReasonFromError(e), Code: core.AsError(e).Code})
			}
		}
		return nil, e
	}
	if len(ps) == 0 {
		err := core.Err("CAPABILITY_UNAVAILABLE", "no external providers for selected KBs", 422)
		if obs != nil {
			for _, kb := range core.Unique(q.Kbs) {
				obs.RecordRoute(kb, core.RouteExecution{Route: "external", Status: core.ExecStatusFailed, Reason: "not_configured", Code: "CAPABILITY_UNAVAILABLE"})
			}
		}
		return nil, err
	}
	items, e := (&adapters.External{Configs: ps}).SearchExternal(ctx, q)
	if e != nil {
		if obs != nil {
			for _, kb := range core.Unique(q.Kbs) {
				if byKB[kb].HasExternal() {
					obs.RecordRoute(kb, core.RouteExecution{Route: "external", Status: core.ExecStatusFailed, Reason: failureReasonFromError(e), Code: core.AsError(e).Code})
				} else {
					obs.RecordRoute(kb, core.RouteExecution{Route: "external", Status: core.ExecStatusSkipped, Reason: "not_configured"})
				}
			}
		}
		return nil, e
	}
	kbCounts := map[string]int{}
	for i := range items {
		for _, kb := range q.Kbs {
			qcfg := byKB[kb]
			for _, p := range qcfg.External {
				if !p.Disabled && items[i].External != nil && p.ID == items[i].External.Provider && p.Revision() == items[i].External.Revision {
					items[i].External.BindingKB = kb
					kbCounts[kb]++
					break
				}
			}
			if items[i].External != nil && items[i].External.BindingKB != "" {
				break
			}
		}
	}
	if obs != nil {
		for _, kb := range core.Unique(q.Kbs) {
			if byKB[kb].HasExternal() {
				obs.RecordRoute(kb, core.RouteExecution{Route: "external", Status: core.ExecStatusExecuted, Count: core.IntPtr(kbCounts[kb])})
			} else {
				obs.RecordRoute(kb, core.RouteExecution{Route: "external", Status: core.ExecStatusSkipped, Reason: "not_configured"})
			}
		}
	}
	return items, nil
}
func readScopedExternal(ctx context.Context, st *store.Store, resolve kbResolver, r core.ExternalReference, q core.Request) (core.Response, error) {
	ids := q.Kbs
	if r.BindingKB != "" {
		if len(ids) > 0 && !core.Subset([]string{r.BindingKB}, ids) {
			return core.Response{}, core.Err("PERMISSION_DENIED", "external reference outside the saved query scope", 403)
		}
		ids = []string{r.BindingKB}
	} else if len(ids) == 0 {
		// 仅未绑定知识库且没有查询范围的旧调用需要枚举。
		kbs, err := st.KBs(ctx)
		if err != nil {
			return core.Response{}, err
		}
		for _, k := range kbs {
			ids = append(ids, k["id"].(string))
		}
	}
	ps, _, e := externalConfigsForKBs(ctx, resolve, ids)
	if e != nil {
		return core.Response{}, e
	}
	return (&adapters.External{Configs: ps}).ReadExternalRange(ctx, r, q)
}
func Rematerialize(d core.Document) core.Document {
	var n core.Document
	_ = json.Unmarshal([]byte(core.JSON(d)), &n)
	n.Edition = core.ID("ed_")
	ids := map[string]string{}
	for i := range n.Chunks {
		c := &n.Chunks[i]
		old := c.ID
		c.ID = core.UUID([]any{n.Edition, c.Key})
		c.Edition = n.Edition
		ids[old] = c.ID
	}
	for i := range n.Supports {
		s := &n.Supports[i]
		s.Edition = n.Edition
		s.ChunkID = ids[s.ChunkID]
		s.ID = "sp_" + core.Hash([]any{s.ChunkID, s.From, s.Relation, s.To, s.Origin})[:32]
	}
	return n
}

func (b *Builder) PublishVectorAlias(ctx context.Context, kb string) error {
	if b.Config.Embedding == nil || b.Config.Qdrant == nil {
		return nil
	}
	q := adapters.Qdrant{Endpoint: *b.Config.Qdrant, Embed: &adapters.Embedder{Config: *b.Config.Embedding}, Origin: b.Store.Origin}
	return q.PublishAlias(ctx, kb)
}
