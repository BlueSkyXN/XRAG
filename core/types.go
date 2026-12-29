// Package core contains transport-independent XRAG operations and result semantics.
package core

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

const Version = "0.12.3"

// Commit is the source revision the binary was built from. It stays "dev"
// unless the build injects it with -ldflags -X.
var Commit = "dev"

type Error struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Hint      string `json:"hint,omitempty"`
	Status    int    `json:"-"`
	Retryable bool   `json:"retryable"`
}

func (e *Error) Error() string               { return e.Code + ": " + e.Message }
func Err(code, msg string, status int) error { return &Error{Code: code, Message: msg, Status: status} }
func AsError(e error) *Error {
	if v, ok := e.(*Error); ok {
		return v
	}
	return &Error{Code: "INTERNAL_ERROR", Message: "operation failed; see server log", Status: 500}
}
func Hash(v any) string {
	b, _ := json.Marshal(v)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
func TextHash(text string) string { h := sha256.Sum256([]byte(text)); return hex.EncodeToString(h[:]) }
func ID(prefix string) string {
	b := make([]byte, 16)
	if _, e := rand.Read(b); e != nil {
		panic(e)
	}
	return prefix + hex.EncodeToString(b)
}
func UUID(v any) string {
	h := Hash(v)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}
func JSON(v any) string { b, _ := json.Marshal(v); return string(b) }

type Filter struct {
	Field string `json:"field"`
	Op    string `json:"op"`
	Value any    `json:"value"`
}
type Request struct {
	Tag             string   `json:"tag,omitempty"`
	LinkedTo        string   `json:"linked_to,omitempty"`
	GroupBy         []string `json:"group_by,omitempty"`
	DistinctBy      string   `json:"distinct_by,omitempty"`
	Kbs             []string `json:"kbs,omitempty"`
	Q               string   `json:"q,omitempty"`
	Name            string   `json:"name,omitempty"`
	ID              string   `json:"id,omitempty"`
	FromID          string   `json:"from_id,omitempty"`
	ToID            string   `json:"to_id,omitempty"`
	Direction       string   `json:"direction,omitempty"`
	MaxHops         int      `json:"max_hops,omitempty"`
	MaxExpansions   int      `json:"max_expansions,omitempty"`
	Depth           int      `json:"depth,omitempty"`
	Within          string   `json:"within,omitempty"`
	Limit           int      `json:"limit,omitempty"`
	MaxChars        int      `json:"max_chars,omitempty"`
	PerFile         int      `json:"per_file,omitempty"`
	CountBy         string   `json:"count_by,omitempty"`
	Compact         bool     `json:"compact,omitempty"`
	IncludeEvidence bool     `json:"include_evidence,omitempty"`
	Filters         []Filter `json:"filters,omitempty"`
	SaveScope       string   `json:"save_scope,omitempty"`
	Trace           bool     `json:"trace,omitempty"`
	Graph           *bool    `json:"graph,omitempty"`
	Rerank          *bool    `json:"rerank,omitempty"`
	External        *bool           `json:"external,omitempty"`
	ExternalProviders []string      `json:"external_providers,omitempty"`
	Semantic        *bool           `json:"semantic,omitempty"`
	Schedule        *bool           `json:"schedule,omitempty"`
	ScheduleBudget  *ScheduleBudget `json:"schedule_budget,omitempty"`
	RequireComplete bool            `json:"require_complete,omitempty"`
	Snippet         bool     `json:"snippet,omitempty"`
	Path            string   `json:"path,omitempty"`
	Ref             string   `json:"ref,omitempty"`
	Refs            []string `json:"refs,omitempty"`
	Offset          int      `json:"offset,omitempty"`
	Length          int      `json:"length,omitempty"`
	ContextLines    int      `json:"context_lines,omitempty"`
	Pattern         string   `json:"pattern,omitempty"`
	GrepUnit        string   `json:"grep_unit,omitempty"`
	ResultID        string   `json:"result_id,omitempty"`
	Cursor          string   `json:"cursor,omitempty"`
}
type Metric struct {
	Value               *int   `json:"value"`
	Accuracy            string `json:"accuracy"`
	Unit                string `json:"unit"`
	CalculationComplete bool   `json:"calculation_complete"`
	Scope               string `json:"scope"`
}

func Count(n int, unit, basis string) Metric { return Metric{&n, "exact", unit, true, basis} }
func Unknown(unit, basis string) Metric      { return Metric{nil, "unknown", unit, false, basis} }

type Coverage struct {
	ExecutionPartial bool   `json:"execution_partial"`
	DisplayTruncated bool   `json:"display_truncated"`
	Approximate      bool   `json:"approximate"`
	Consistency      string `json:"consistency"`
	ScopeBasis       string `json:"scope_basis"`
}
// Execution status constants distinguish what actually happened for a KB or route.
// Consumers must never infer "no match" merely from an absent stage or missing IDs.
const (
	ExecStatusExecuted           = "executed"
	ExecStatusSkipped            = "skipped"
	ExecStatusFailed             = "failed"
	ExecStatusInsufficientRecord = "insufficient_record"
)

type Step struct {
	Stage      string   `json:"stage"`
	Count      int      `json:"count"`
	IDs        []string `json:"ids,omitempty"`
	DurationMS int64    `json:"duration_ms"`
	Note       string   `json:"note,omitempty"`
	KB         string   `json:"kb,omitempty"`
	Status     string   `json:"status,omitempty"`
	Reason     string   `json:"reason,omitempty"`
}

// RouteExecution records the actual runtime outcome of one retrieval or ranking
// route for a specific knowledge base.
type RouteExecution struct {
	Route  string `json:"route"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
	Code   string `json:"code,omitempty"`
	Count  *int   `json:"count,omitempty"`
	// Distinct ranking paths used by successful semantic generations.
	VectorBackends []string `json:"vector_backends,omitempty"`
}

// KBExecution summarizes observed capabilities and actual route outcomes for a
// single knowledge base during one query.
type KBExecution struct {
	KB           string           `json:"kb"`
	Status       string           `json:"status"`
	Capabilities map[string]bool  `json:"capabilities,omitempty"`
	Routes       []RouteExecution `json:"routes,omitempty"`
	Note         string           `json:"note,omitempty"`
}

type execObserverKey struct{}

// ExecutionObserver collects per-KB capability and route execution facts during
// a query without altering existing adapter interfaces.
type ExecutionObserver struct {
	mu           sync.Mutex
	kbs          []string
	capabilities map[string]map[string]bool
	routes       map[string]map[string]RouteExecution
	routeOrder   map[string][]string
}

func NewExecutionObserver(kbs []string) *ExecutionObserver {
	return &ExecutionObserver{
		kbs:          Unique(kbs),
		capabilities: map[string]map[string]bool{},
		routes:       map[string]map[string]RouteExecution{},
		routeOrder:   map[string][]string{},
	}
}

func WithExecutionObserver(ctx context.Context, obs *ExecutionObserver) context.Context {
	if obs == nil {
		return ctx
	}
	return context.WithValue(ctx, execObserverKey{}, obs)
}

func ObserverFromContext(ctx context.Context) *ExecutionObserver {
	if ctx == nil {
		return nil
	}
	obs, _ := ctx.Value(execObserverKey{}).(*ExecutionObserver)
	return obs
}

func (o *ExecutionObserver) KBs() []string {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.kbs...)
}

func (o *ExecutionObserver) SetCapabilities(kb string, caps map[string]bool) {
	if o == nil || kb == "" {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.capabilities[kb] == nil {
		o.capabilities[kb] = map[string]bool{}
	}
	for k, v := range caps {
		o.capabilities[kb][k] = v
	}
}

func (o *ExecutionObserver) RecordRoute(kb string, rec RouteExecution) {
	if o == nil || kb == "" || rec.Route == "" {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.routes[kb] == nil {
		o.routes[kb] = map[string]RouteExecution{}
	}
	if _, exists := o.routes[kb][rec.Route]; !exists {
		o.routeOrder[kb] = append(o.routeOrder[kb], rec.Route)
	}
	o.routes[kb][rec.Route] = rec
}

func (o *ExecutionObserver) HasRoute(kb, route string) bool {
	if o == nil || kb == "" || route == "" {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	_, ok := o.routes[kb][route]
	return ok
}

// ByKB builds a deterministic map of KBExecution keyed by KB ID.
func (o *ExecutionObserver) ByKB(kbs []string) map[string]KBExecution {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	seen := map[string]bool{}
	order := []string{}
	add := func(kb string) {
		if kb != "" && !seen[kb] {
			seen[kb] = true
			order = append(order, kb)
		}
	}
	for _, kb := range kbs {
		add(kb)
	}
	for _, kb := range o.kbs {
		add(kb)
	}
	extra := []string{}
	for kb := range o.routes {
		if !seen[kb] {
			extra = append(extra, kb)
		}
	}
	for kb := range o.capabilities {
		if !seen[kb] {
			extra = append(extra, kb)
		}
	}
	sort.Strings(extra)
	for _, kb := range extra {
		add(kb)
	}

	out := make(map[string]KBExecution, len(order))
	for _, kb := range order {
		var caps map[string]bool
		if len(o.capabilities[kb]) > 0 {
			caps = make(map[string]bool, len(o.capabilities[kb]))
			for k, v := range o.capabilities[kb] {
				caps[k] = v
			}
		}
		routes := make([]RouteExecution, 0, len(o.routeOrder[kb]))
		hasFailed, hasExecuted, hasSkipped := false, false, false
		for _, rname := range o.routeOrder[kb] {
			rec := o.routes[kb][rname]
			routes = append(routes, rec)
			switch rec.Status {
			case ExecStatusFailed:
				hasFailed = true
			case ExecStatusExecuted:
				hasExecuted = true
			case ExecStatusSkipped:
				hasSkipped = true
			}
		}
		status := ExecStatusInsufficientRecord
		switch {
		case hasFailed:
			status = ExecStatusFailed
		case hasExecuted:
			status = ExecStatusExecuted
		case hasSkipped:
			status = ExecStatusSkipped
		}
		out[kb] = KBExecution{
			KB:           kb,
			Status:       status,
			Capabilities: caps,
			Routes:       routes,
		}
	}
	return out
}

// ExtractKBExecutions decodes strategy["by_kb"] from either an in-memory
// map[string]KBExecution or a JSON-decoded map[string]any.
func ExtractKBExecutions(strategy map[string]any) (map[string]KBExecution, bool) {
	if strategy == nil {
		return nil, false
	}
	raw, ok := strategy["by_kb"]
	if !ok || raw == nil {
		return nil, false
	}
	if direct, ok := raw.(map[string]KBExecution); ok {
		cp := make(map[string]KBExecution, len(direct))
		for k, v := range direct {
			cp[k] = v
		}
		return cp, len(cp) > 0
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, false
	}
	var out map[string]KBExecution
	if err := json.Unmarshal(b, &out); err != nil || len(out) == 0 {
		return nil, false
	}
	return out, true
}

// ExtractKBExecution decodes the per-KB execution record for kb from strategy["by_kb"].
func ExtractKBExecution(strategy map[string]any, kb string) (KBExecution, bool) {
	all, ok := ExtractKBExecutions(strategy)
	if !ok {
		return KBExecution{}, false
	}
	exec, found := all[kb]
	return exec, found
}

// IntPtr returns a pointer to n for optional structured counts.
func IntPtr(n int) *int { return &n }
type Item struct {
	Kind          string             `json:"kind"`
	ID            string             `json:"id,omitempty"`
	Ref           string             `json:"ref,omitempty"`
	KB            string             `json:"kb,omitempty"`
	Path          string             `json:"path,omitempty"`
	Edition       string             `json:"edition_id,omitempty"`
	ChunkID       string             `json:"chunk_id,omitempty"`
	ChunkKey      string             `json:"chunk_key,omitempty"`
	FileHash      string             `json:"file_hash,omitempty"`
	Title         string             `json:"title,omitempty"`
	Text          string             `json:"text,omitempty"`
	Score         float64            `json:"score,omitempty"`
	Ranking       string             `json:"ranking,omitempty"`
	Routes        []string           `json:"routes,omitempty"`
	LineStart     int                `json:"line_start,omitempty"`
	LineEnd       int                `json:"line_end,omitempty"`
	Fields        map[string]any     `json:"fields,omitempty"`
	EntityID      string             `json:"entity_id,omitempty"`
	Name          string             `json:"name,omitempty"`
	Mentions      int                `json:"mentions,omitempty"`
	From          string             `json:"from,omitempty"`
	To            string             `json:"to,omitempty"`
	Relation      string             `json:"relation,omitempty"`
	Supports      int                `json:"support_count,omitempty"`
	Edges         []Support          `json:"edges,omitempty"`
	Nodes         []string           `json:"nodes,omitempty"`
	Refs          []string           `json:"support_refs,omitempty"`
	TextAvailable *bool              `json:"text_available,omitempty"`
	More          bool               `json:"content_truncated,omitempty"`
	CharStart     int                `json:"char_start,omitempty"`
	CharEnd       int                `json:"char_end,omitempty"`
	External      *ExternalReference `json:"external,omitempty"`
}
type Response struct {
	Failure       *Error         `json:"failure,omitempty"`
	SchemaVersion string         `json:"schema_version"`
	QueryID       string         `json:"query_id"`
	Action        string         `json:"action"`
	Mode          string         `json:"mode"`
	Kbs           []string       `json:"kbs"`
	Items         []Item         `json:"items"`
	Returned      int            `json:"returned"`
	Total         Metric         `json:"total"`
	Coverage      Coverage       `json:"coverage"`
	Handle        string         `json:"handle,omitempty"`
	SavedScope    *SavedScope    `json:"saved_scope,omitempty"`
	MatchedChunks *int           `json:"matched_chunks,omitempty"`
	ResultID      string         `json:"result_id,omitempty"`
	NextCursor    string         `json:"next_cursor,omitempty"`
	CacheComplete bool           `json:"cache_complete"`
	Strategy      map[string]any `json:"strategy"`
	Notes         []string       `json:"notes"`
	Trace         []Step         `json:"trace,omitempty"`
	Data          any            `json:"data,omitempty"`
	SummaryRef    string         `json:"summary_ref,omitempty"`
}
type Chunk struct {
	// MentionNames is populated only in the compact query projection. An empty
	// non-nil slice means the original was inspected and had no explicit mentions.
	MentionNames []string       `json:"query_mentions"`
	ID           string         `json:"chunk_id"`
	Key          string         `json:"chunk_key"`
	KB           string         `json:"kb"`
	Path         string         `json:"path"`
	Edition      string         `json:"edition_id"`
	FileHash     string         `json:"file_hash"`
	Title        string         `json:"title"`
	Heading      []string       `json:"heading_path"`
	Text         string         `json:"text"`
	Start        int            `json:"char_start"`
	End          int            `json:"char_end"`
	LineStart    int            `json:"line_start"`
	LineEnd      int            `json:"line_end"`
	Fields       map[string]any `json:"fields"`
	Vector       []float64      `json:"vector,omitempty"`
	Generation   string         `json:"generation,omitempty"`
	TextMissing  bool           `json:"text_missing,omitempty"`
	VectorState  string         `json:"vector_state,omitempty"`
	GraphState   string         `json:"graph_state,omitempty"`
}
type Document struct {
	Note              *NoteMetadata  `json:"query_note,omitempty"`
	SourceHash        string         `json:"source_hash,omitempty"`
	Dictionary        []string       `json:"dictionary,omitempty"`
	KB                string         `json:"kb"`
	Path              string         `json:"path"`
	Source            string         `json:"source"`
	SourceRevision    string         `json:"source_revision,omitempty"`
	SourceConsistency string         `json:"source_consistency,omitempty"`
	Edition           string         `json:"edition_id"`
	FileHash          string         `json:"file_hash"`
	Title             string         `json:"title"`
	Body              string         `json:"body"`
	Fields            map[string]any `json:"fields"`
	Chunks            []Chunk        `json:"chunks"`
	Supports          []Support      `json:"supports"`
	Settings          string         `json:"settings_hash"`
	Kind              string         `json:"kind"`
}
type Support struct {
	ID       string `json:"support_id"`
	KB       string `json:"kb"`
	Path     string `json:"path"`
	Edition  string `json:"edition_id"`
	ChunkID  string `json:"chunk_id"`
	From     string `json:"from"`
	To       string `json:"to"`
	Relation string `json:"relation"`
	Evidence string `json:"evidence,omitempty"`
	Origin   string `json:"origin"`

	EvidenceIndex *int `json:"evidence_index,omitempty"`
}
type View struct {
	Compact   bool       `json:"compact,omitempty"`
	Origin    string     `json:"origin"`
	Epoch     int64      `json:"withdrawal_epoch"`
	Documents []Document `json:"documents"`
	Mode      string     `json:"mode"`
	At        time.Time  `json:"at"`
}
type Ref struct {
	Origin     string `json:"o"`
	KB         string `json:"k"`
	Path       string `json:"p"`
	Edition    string `json:"e"`
	ChunkID    string `json:"c,omitempty"`
	RangeStart *int   `json:"s,omitempty"`
	RangeEnd   *int   `json:"t,omitempty"`
	FileHash   string `json:"h"`
	ResultID   string `json:"r,omitempty"`
	Index      int    `json:"i,omitempty"`
	Generation string `json:"g,omitempty"`
}

func EncodeRef(r Ref) string { return "xr1:" + base64.RawURLEncoding.EncodeToString([]byte(JSON(r))) }
func DecodeRef(s string) (Ref, error) {
	var r Ref
	if !strings.HasPrefix(s, "xr1:") || len(s) > 8192 {
		return r, Err("LEGACY_REF_UNVERSIONED", "expected an xr1 reference", 409)
	}
	b, e := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(s, "xr1:"))
	if e != nil {
		return r, Err("INVALID_ARGUMENT", "invalid reference", 400)
	}
	if e = json.Unmarshal(b, &r); e != nil || r.Origin == "" {
		return r, Err("INVALID_ARGUMENT", "invalid reference body", 400)
	}
	return r, nil
}

func documentRef(origin string, d Document) Ref {
	return Ref{Origin: origin, KB: d.KB, Path: d.Path, Edition: d.Edition, FileHash: d.FileHash}
}

func chunkRef(origin string, c Chunk) Ref {
	return Ref{Origin: origin, KB: c.KB, Path: c.Path, Edition: c.Edition, FileHash: c.FileHash, ChunkID: c.ID, Generation: c.Generation}
}

func ChunkItem(c Chunk, origin string) Item {
	available := !c.TextMissing
	return Item{TextAvailable: &available, Kind: "chunk", KB: c.KB, Path: c.Path, Edition: c.Edition, ChunkID: c.ID, ChunkKey: c.Key, FileHash: c.FileHash, Title: c.Title, Text: c.Text, Fields: c.Fields, LineStart: c.LineStart, LineEnd: c.LineEnd, Ref: EncodeRef(chunkRef(origin, c))}
}

type Ranked struct {
	ID    string
	Score float64
}
type ReadData struct {
	Ref          string `json:"ref"`
	KB           string `json:"kb"`
	Path         string `json:"path"`
	Edition      string `json:"edition_id"`
	Text         string `json:"text"`
	Offset       int    `json:"offset"`
	Length       int    `json:"length"`
	TotalChars   int    `json:"total_chars"`
	NextOffset   *int   `json:"next_offset"`
	Freshness    string `json:"freshness"`
	Availability string `json:"availability"`
	FileHash     string `json:"file_hash"`
	Kind         string `json:"kind"`
	// Window is set only when context_lines is requested for a chunk reference.
	// It comes from the same pinned edition as the chunk, never from the current file.
	Window *ReadWindow `json:"window,omitempty"`
}

// ReadWindow holds whole source lines around a cited chunk. Line numbers are 1-based
// and refer to the edition's original file, including front matter.
type ReadWindow struct {
	LineStart  int    `json:"line_start"`
	LineEnd    int    `json:"line_end"`
	CiteStart  int    `json:"cite_start"`
	CiteEnd    int    `json:"cite_end"`
	TotalLines int    `json:"total_lines"`
	Text       string `json:"text"`
}
type Cache struct {
	Kind    string          `json:"kind"`
	Owner   string          `json:"owner"`
	Expires int64           `json:"expires"`
	Epoch   int64           `json:"epoch"`
	Kbs     []string        `json:"kbs"`
	Data    json.RawMessage `json:"data"`
}
type Repository interface {
	Snapshot(context.Context, []string) (View, error)
	Read(context.Context, Ref) (Document, *Chunk, string, error)
	Lexical(context.Context, View, string) ([]Ranked, error)
	PutCache(context.Context, string, Cache) error
	GetCache(context.Context, string) (Cache, error)
	Epoch(context.Context) (int64, error)
}
type Semantic interface {
	Search(context.Context, View, string) ([]Ranked, error)
	Label() string
}
type GraphReader interface {
	Supports(context.Context, View) ([]Support, error)
}
type Reranker interface {
	Rank(context.Context, string, []Item) ([]Item, error)
}

func Bool(v *bool) bool { return v != nil && *v }

// Off reports an explicit false, for options that are on unless turned off.
func Off(v *bool) bool { return v != nil && !*v }
func Unique(xs []string) []string {
	m := map[string]bool{}
	out := []string{}
	for _, s := range xs {
		if !m[s] {
			out = append(out, s)
			m[s] = true
		}
	}
	return out
}
func ValueString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	default:
		return fmt.Sprint(x)
	}
}

// ExternalReference pins the configured provider revision, never an arbitrary URL supplied by a caller.
type ExternalReference struct {
	BindingKB   string `json:"binding_kb,omitempty"`
	Provider    string `json:"provider"`
	Kind        string `json:"kind,omitempty"`
	Revision    string `json:"revision"`
	UpstreamRef string `json:"upstream_ref"`
	Origin      string `json:"origin,omitempty"`
}
type ExternalSearch interface {
	SearchExternal(context.Context, Request) ([]Item, error)
	ReadExternal(context.Context, ExternalReference) (any, error)
}
type MetadataReader interface {
	Discover(context.Context, []string) (map[string]any, error)
}
type EvidenceReader interface {
	ReadEvidence(context.Context, string, string, []string) (any, bool, error)
}

// OperationLeaser optionally holds a repository read lease across all query
// reads, cache publication and page hydration. It never starts a server.
type OperationLeaser interface {
	BeginOperation(context.Context) (context.Context, func(), error)
}
