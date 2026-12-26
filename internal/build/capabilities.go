package build

import (
	"context"
	"maps"

	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/store"
)

// QueryDefaults holds the server-wide default providers available to read-only
// query assembly. Build-only plugins (parsers, extractors) are intentionally
// excluded so query assembly never depends on build-time tooling.
type QueryDefaults struct {
	PGVector  map[string]string
	Embedding *adapters.Endpoint
	Qdrant    *adapters.Endpoint
	Neo4j     *adapters.NeoConfig
	Chat      *adapters.Endpoint
	Rerank    *adapters.Endpoint
	External  []adapters.ExternalConfig
	GraphMode string
}

// QueryDefaultsFromConfig extracts read-only query provider defaults from an
// adapters.Config without copying build-time plugin or parser fields.
func QueryDefaultsFromConfig(cfg adapters.Config) QueryDefaults {
	return QueryDefaults{
		Embedding: cloneEndpoint(cfg.Embedding),
		Qdrant:    cloneEndpoint(cfg.Qdrant),
		Neo4j:     cloneNeoConfig(cfg.Neo4j),
		Chat:      cloneEndpoint(cfg.Chat),
		Rerank:    cloneEndpoint(cfg.Rerank),
		External:  cloneExternalConfigs(cfg.External),
		GraphMode: cfg.Graph.Mode,
	}
}

// KBQueryConfig is the immutable, per-KB read-only configuration resolved for a
// single query request.
type KBQueryConfig struct {
	KB               string
	PGVector         string
	SettingsRevision int
	Budget           store.BudgetPolicy
	Embedding        *adapters.Endpoint
	Qdrant           *adapters.Endpoint
	Neo4j            *adapters.NeoConfig
	Chat             *adapters.Endpoint
	Rerank           *adapters.Endpoint
	External         []adapters.ExternalConfig
	GraphMode        string
}

func (c KBQueryConfig) clone() KBQueryConfig {
	return KBQueryConfig{
		KB:               c.KB,
		PGVector:         c.PGVector,
		SettingsRevision: c.SettingsRevision,
		Budget:           c.Budget,
		Embedding:        cloneEndpoint(c.Embedding),
		Qdrant:           cloneEndpoint(c.Qdrant),
		Neo4j:            cloneNeoConfig(c.Neo4j),
		Chat:             cloneEndpoint(c.Chat),
		Rerank:           cloneEndpoint(c.Rerank),
		External:         cloneExternalConfigs(c.External),
		GraphMode:        c.GraphMode,
	}
}

func (c KBQueryConfig) HasEmbedding() bool { return c.Embedding != nil }
func (c KBQueryConfig) HasQdrant() bool    { return c.Qdrant != nil }
func (c KBQueryConfig) HasNeo4j() bool     { return c.Neo4j != nil }
func (c KBQueryConfig) HasRerank() bool    { return c.Rerank != nil }
func (c KBQueryConfig) HasExternal() bool {
	for _, p := range c.External {
		if !p.Disabled {
			return true
		}
	}
	return false
}

// AsAdapterConfig projects read-only query providers into an adapters.Config
// without build-time parser or extractor settings.
func (c KBQueryConfig) AsAdapterConfig() adapters.Config {
	return adapters.Config{
		Embedding: cloneEndpoint(c.Embedding),
		Qdrant:    cloneEndpoint(c.Qdrant),
		Neo4j:     cloneNeoConfig(c.Neo4j),
		Chat:      cloneEndpoint(c.Chat),
		Rerank:    cloneEndpoint(c.Rerank),
		External:  cloneExternalConfigs(c.External),
		Graph:     adapters.GraphOptions{Mode: c.GraphMode},
	}
}

// MeterContext attaches per-KB query metering using the pinned budget policy.
func (c KBQueryConfig) MeterContext(ctx context.Context, s *store.Store, run, owner string) context.Context {
	return adapters.WithMeter(ctx, &store.Meter{Store: s, KB: c.KB, Run: run, Owner: owner, Policy: c.Budget})
}

// QueryAssembler resolves read-only per-request query configurations and
// assembles core.Engine instances independently of build-time plugin validation.
type QueryAssembler struct {
	Store    *store.Store
	Defaults QueryDefaults
}

// QueryAssembly holds the pinned per-request read-only KB configurations and
// derived query capabilities for one request.
type QueryAssembly struct {
	Store    *store.Store
	Defaults QueryDefaults
	KBs      []string
	byKB     map[string]KBQueryConfig
	Semantic bool
	Rerank   bool
	External bool
}

// ResolveKB resolves the read-only query configuration for a single KB,
// honoring per-KB provider wholesale override rules without checking build plugins.
func (qa *QueryAssembler) ResolveKB(ctx context.Context, kb string) (KBQueryConfig, error) {
	k, err := qa.Store.KBSettings(ctx, kb)
	if err != nil {
		return KBQueryConfig{}, err
	}
	cfg := KBQueryConfig{
		KB:               kb,
		PGVector:         qa.Defaults.PGVector[kb],
		SettingsRevision: k.Revision,
		Budget:           k.Budget,
		Embedding:        cloneEndpoint(qa.Defaults.Embedding),
		Qdrant:           cloneEndpoint(qa.Defaults.Qdrant),
		Neo4j:            cloneNeoConfig(qa.Defaults.Neo4j),
		Chat:             cloneEndpoint(qa.Defaults.Chat),
		Rerank:           cloneEndpoint(qa.Defaults.Rerank),
		External:         cloneExternalConfigs(qa.Defaults.External),
		GraphMode:        qa.Defaults.GraphMode,
	}
	if k.Providers != nil {
		cfg.Embedding = cloneEndpoint(k.Providers.Embedding)
		cfg.Qdrant = cloneEndpoint(k.Providers.Qdrant)
		cfg.Neo4j = cloneNeoConfig(k.Providers.Neo4j)
		cfg.Chat = cloneEndpoint(k.Providers.Chat)
		cfg.Rerank = cloneEndpoint(k.Providers.Rerank)
		cfg.External = cloneExternalConfigs(k.Providers.External)
		cfg.GraphMode = k.Providers.Graph.Mode
	}
	if core.JSON(k.Graph) != "{}" {
		cfg.GraphMode = k.Graph.Mode
	}
	return cfg, nil
}

// Assemble resolves and pins read-only query configurations for all requested
// KBs once per request.
func (qa *QueryAssembler) Assemble(ctx context.Context, kbs []string) (*QueryAssembly, error) {
	uniqueKBs := core.Unique(kbs)
	assembly := &QueryAssembly{
		Store:    qa.Store,
		Defaults: qa.Defaults,
		KBs:      uniqueKBs,
		byKB:     make(map[string]KBQueryConfig, len(uniqueKBs)),
	}
	for _, kb := range uniqueKBs {
		cfg, err := qa.ResolveKB(ctx, kb)
		if err != nil {
			return nil, err
		}
		assembly.byKB[kb] = cfg
		if cfg.HasEmbedding() {
			assembly.Semantic = true
		}
		if cfg.HasRerank() {
			assembly.Rerank = true
		}
		if cfg.HasExternal() {
			assembly.External = true
		}
	}
	return assembly, nil
}

// EngineFor resolves per-request query configuration and returns a ready core.Engine.
func (qa *QueryAssembler) EngineFor(ctx context.Context, kbs []string) (*core.Engine, error) {
	assembly, err := qa.Assemble(ctx, kbs)
	if err != nil {
		return nil, err
	}
	return assembly.Engine(), nil
}

// QueryCapabilities reports read-only query capabilities for a KB without
// failing on missing build-time plugins.
func (qa *QueryAssembler) QueryCapabilities(ctx context.Context, kb string) (map[string]any, error) {
	cfg, err := qa.ResolveKB(ctx, kb)
	if err != nil {
		return nil, err
	}
	graph := "SQLite explicit relations"
	if cfg.HasNeo4j() {
		graph = "neo4j-query-api"
	}
	return map[string]any{
		"embedding":         cfg.HasEmbedding(),
		"qdrant":            cfg.HasQdrant(),
		"pgvector":          cfg.PGVector != "",
		"wiki":              cfg.Chat != nil,
		"rerank":            cfg.HasRerank(),
		"external":          cfg.HasExternal(),
		"graph_backend":     graph,
		"graph_mode":        cfg.GraphMode,
		"settings_revision": cfg.SettingsRevision,
	}, nil
}

// ConfigFor returns a defensive copy of the pinned read-only query config for kb.
func (a *QueryAssembly) ConfigFor(kb string) (KBQueryConfig, bool) {
	if a == nil {
		return KBQueryConfig{}, false
	}
	cfg, ok := a.byKB[kb]
	if !ok {
		return KBQueryConfig{}, false
	}
	return cfg.clone(), true
}

// ExtendDiscovery 复用本次查询的配置快照，不检查构建插件、不连接上游。
// 当前配置和实际执行分开返回，旧文件版仍可能引用不同的索引代际。
func (a *QueryAssembly) ExtendDiscovery(data map[string]any) {
	byKB, _ := data["by_kb"].(map[string]map[string]any)
	for kb, item := range byKB {
		cfg, ok := a.byKB[kb]
		if !ok {
			continue
		}
		vector := "none"
		if cfg.HasEmbedding() {
			switch {
			case cfg.PGVector != "":
				vector = "pgvector"
			case cfg.HasQdrant():
				vector = "qdrant"
			default:
				vector = "sqlite"
			}
		}
		item["vector_backend"] = vector
		item["graph_backend"] = "sqlite"
		if cfg.HasNeo4j() {
			item["graph_backend"] = "neo4j"
		}
		item["rerank"] = cfg.HasRerank()
		providers := []map[string]string{}
		for _, p := range cfg.External {
			if p.Disabled {
				continue
			}
			kind := p.Kind
			if kind == "" {
				kind = "xrag"
			}
			providers = append(providers, map[string]string{"id": p.ID, "kind": kind})
		}
		item["external_providers"] = providers
	}
}

// Engine constructs a read-only core.Engine backed by the pinned QueryAssembly.
func (a *QueryAssembly) Engine() *core.Engine {
	kbCaps := make(map[string]map[string]bool, len(a.byKB))
	for kb, cfg := range a.byKB {
		kbCaps[kb] = map[string]bool{
			"semantic": cfg.HasEmbedding(),
			"graph":    true,
			"rerank":   cfg.HasRerank(),
			"external": cfg.HasExternal(),
		}
	}
	e := &core.Engine{
		Repo:           a.Store,
		Mode:           "server",
		Graph:          scopedGraph{Builder: &Builder{Store: a.Store}},
		KBCapabilities: kbCaps,
	}
	if a.Semantic {
		e.Semantic = assembledSemantic{Assembly: a}
	}
	if a.Rerank {
		e.Rerank = assembledRerank{Assembly: a}
	}
	if a.External {
		e.External = assembledExternal{Assembly: a}
	}
	return e
}

// Plan computes the pure baseline QueryPlan for this pinned read-only assembly.
func (a *QueryAssembly) Plan(action string, q core.Request) (core.QueryPlan, error) {
	return a.Engine().Plan(action, q)
}

// QueryAssembler derives a read-only QueryAssembler from a Builder without
// carrying over build-time plugins, parsers, or extractors.
func (b *Builder) QueryAssembler() *QueryAssembler {
	defaults := QueryDefaultsFromConfig(b.Config)
	defaults.PGVector = maps.Clone(b.PGVector)
	return &QueryAssembler{
		Store:    b.Store,
		Defaults: defaults,
	}
}

// AssembleQuery resolves a pinned read-only QueryAssembly for kbs.
func (b *Builder) AssembleQuery(ctx context.Context, kbs []string) (*QueryAssembly, error) {
	return b.QueryAssembler().Assemble(ctx, kbs)
}

// EngineFor preserves the Builder entry point while delegating to the read-only
// QueryAssembler so retrieval never depends on build-time plugins.
func (b *Builder) EngineFor(ctx context.Context, kbs []string) (*core.Engine, error) {
	return b.QueryAssembler().EngineFor(ctx, kbs)
}

// Capabilities resolves full build + query diagnostics for a KB (via ForKB),
// so missing build-time parser or extractor plugins are still detected and reported.
func (b *Builder) Capabilities(ctx context.Context, kb string) (map[string]any, error) {
	bb, e := b.ForKB(ctx, kb)
	if e != nil {
		return nil, e
	}
	c := bb.Config
	graph := "SQLite explicit relations"
	if c.Neo4j != nil {
		graph = "neo4j-query-api"
	}
	ext := false
	for _, p := range c.External {
		ext = ext || !p.Disabled
	}
	return map[string]any{"embedding": c.Embedding != nil, "qdrant": c.Qdrant != nil, "pgvector": b.PGVector[kb] != "", "wiki": c.Chat != nil, "rerank": c.Rerank != nil, "external": ext, "graph_backend": graph, "graph_mode": c.Graph.Mode, "parser": bb.Options.Parser, "settings_revision": bb.Options.Revision}, nil
}

func cloneEndpoint(ep *adapters.Endpoint) *adapters.Endpoint {
	if ep == nil {
		return nil
	}
	cp := *ep
	return &cp
}

func cloneNeoConfig(cfg *adapters.NeoConfig) *adapters.NeoConfig {
	if cfg == nil {
		return nil
	}
	cp := *cfg
	return &cp
}

func cloneExternalConfigs(xs []adapters.ExternalConfig) []adapters.ExternalConfig {
	if len(xs) == 0 {
		return nil
	}
	out := make([]adapters.ExternalConfig, len(xs))
	copy(out, xs)
	for i := range out {
		if len(out[i].Kbs) > 0 {
			out[i].Kbs = append([]string(nil), out[i].Kbs...)
		}
	}
	return out
}
