package store

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/BlueSkyXN/XRAG/core"
	db "github.com/BlueSkyXN/XRAG/internal/sqlite"
)

var iteration7Schema = []string{
	`CREATE TABLE IF NOT EXISTS query_document(id TEXT PRIMARY KEY NOT NULL,kb TEXT NOT NULL,path TEXT NOT NULL,data TEXT NOT NULL)`,
	`CREATE INDEX IF NOT EXISTS query_document_kb ON query_document(kb,path)`,
	`CREATE TRIGGER IF NOT EXISTS query_document_delete AFTER DELETE ON edition BEGIN DELETE FROM query_document WHERE id=old.id; END`,
	`CREATE TABLE IF NOT EXISTS chunk_vector_f64(
		id TEXT PRIMARY KEY NOT NULL REFERENCES chunk(id) ON DELETE CASCADE,
		generation TEXT NOT NULL, data BLOB NOT NULL)`,
	`CREATE TRIGGER IF NOT EXISTS chunk_vector_invalidate AFTER UPDATE OF data ON chunk
		BEGIN DELETE FROM chunk_vector_f64 WHERE id=old.id; END`,
}

// QueryStats records optional read-path counters when attached via WithQueryStats.
// Zero cost when not attached to ctx.
type QueryStats struct {
	CatalogRowsScanned int
	QueryDocsLoaded    int
	QueryBytesRead     int
	QueryDocsReused    int
	ChunksMaterialized int
	FTSQueriesRun      int
	FTSScannedRows     int
	KnownFieldProbes   int
}

type queryStatsKey struct{}

// WithQueryStats attaches a per-call QueryStats collector to ctx for tests and benchmarks.
func WithQueryStats(ctx context.Context, st *QueryStats) context.Context {
	if st == nil {
		return ctx
	}
	return context.WithValue(ctx, queryStatsKey{}, st)
}

func queryStats(ctx context.Context) *QueryStats {
	st, _ := ctx.Value(queryStatsKey{}).(*QueryStats)
	return st
}

// Materialized at Stage in the same transaction as the edition and chunk index.
// This does not alter the canonical source, chunk keys or immutable references.
func queryDocument(d core.Document) core.Document {
	if core.IsNotePath(d.Path) {
		note := core.ParseNote(d)
		d.Note = &note
	}
	d.Body = ""
	d.Chunks = append([]core.Chunk(nil), d.Chunks...)
	for i := range d.Chunks {
		c := &d.Chunks[i]
		c.MentionNames = append([]string{}, core.Mentions(*c)...)
		c.Text = ""
		c.Vector = nil
	}
	return d
}

func sortedMapIDs(ids map[string]bool) []string {
	out := make([]string, 0, len(ids))
	for id := range ids {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// pushdownPlan compiles request filters into prioritized SQL predicates
// (fixed editions -> kb -> exact path / path-boundary prefix -> title -> fields.*)
// while preserving exact core.MatchFilter and unknown-field error semantics.
type pushdownPlan struct {
	allKBs       []string
	kbs          []string
	paths        []string
	hasPaths     bool
	prefix       string // trimmed prefix when hasPrefix is true (matches exact path == prefix OR prefix+"/"..*)
	hasPrefix    bool
	titles       []string
	hasTitles    bool
	fieldFilters []core.Filter
	requiredKeys []string
	impossible   bool
}

func extractJSONStrings(v any) []string {
	want, ok := v.([]any)
	if !ok {
		want = []any{v}
	}
	out := make([]string, 0, len(want))
	for _, b := range want {
		if s, ok := b.(string); ok {
			out = append(out, s)
			continue
		}
		if b != nil {
			var s string
			if json.Unmarshal([]byte(core.JSON(b)), &s) == nil {
				out = append(out, s)
			}
		}
	}
	return core.Unique(out)
}

func intersectStrings(a, b []string) []string {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	set := make(map[string]bool, len(b))
	for _, s := range b {
		set[s] = true
	}
	out := make([]string, 0, len(a))
	for _, s := range a {
		if set[s] {
			out = append(out, s)
		}
	}
	return out
}

func isSafeJSONFieldKey(k string) bool {
	if len(k) == 0 || len(k) > 128 {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

func compilePushdown(kbs []string, filters []core.Filter) (pushdownPlan, error) {
	allKBs := core.Unique(kbs)
	plan := pushdownPlan{
		allKBs: allKBs,
		kbs:    append([]string(nil), allKBs...),
	}
	if len(allKBs) == 0 {
		plan.impossible = true
	}
	rawPrefixes := []string{}
	for _, f := range filters {
		switch f.Field {
		case "path":
			switch f.Op {
			case "eq", "in":
				vals := extractJSONStrings(f.Value)
				if !plan.hasPaths {
					plan.paths = vals
					plan.hasPaths = true
				} else {
					plan.paths = intersectStrings(plan.paths, vals)
				}
				if len(plan.paths) == 0 {
					plan.impossible = true
				}
			case "prefix":
				raw := fmt.Sprint(f.Value)
				if raw != "" {
					rawPrefixes = append(rawPrefixes, raw)
				}
			default:
				return plan, core.Err("FILTER_UNSUPPORTED", "supported filter ops: eq, in, prefix", 422)
			}
		case "kb":
			switch f.Op {
			case "eq", "in":
				vals := extractJSONStrings(f.Value)
				plan.kbs = intersectStrings(plan.kbs, vals)
				if len(plan.kbs) == 0 {
					plan.impossible = true
				}
			case "prefix":
				return plan, core.Err("FILTER_UNSUPPORTED", "prefix is only available for path", 422)
			default:
				return plan, core.Err("FILTER_UNSUPPORTED", "supported filter ops: eq, in, prefix", 422)
			}
		case "title":
			switch f.Op {
			case "eq", "in":
				vals := extractJSONStrings(f.Value)
				if !plan.hasTitles {
					plan.titles = vals
					plan.hasTitles = true
				} else {
					plan.titles = intersectStrings(plan.titles, vals)
				}
				if len(plan.titles) == 0 {
					plan.impossible = true
				}
			case "prefix":
				return plan, core.Err("FILTER_UNSUPPORTED", "prefix is only available for path", 422)
			default:
				return plan, core.Err("FILTER_UNSUPPORTED", "supported filter ops: eq, in, prefix", 422)
			}
		default:
			if !strings.HasPrefix(f.Field, "fields.") {
				return plan, core.Err("FILTER_UNSUPPORTED", "field must be path/kb/title or fields.<name>", 422)
			}
			switch f.Op {
			case "eq", "in", "gt", "gte", "lt", "lte":
				key := strings.TrimPrefix(f.Field, "fields.")
				plan.fieldFilters = append(plan.fieldFilters, f)
				plan.requiredKeys = append(plan.requiredKeys, key)
				// Detect provably empty or null-only want lists (a != nil always fails).
				want, ok := f.Value.([]any)
				if !ok {
					want = []any{f.Value}
				}
				hasNonNil := false
				for _, w := range want {
					if w != nil {
						hasNonNil = true
						break
					}
				}
				if !hasNonNil {
					plan.impossible = true
				}
			case "prefix":
				return plan, core.Err("FILTER_UNSUPPORTED", "prefix is only available for path", 422)
			default:
				return plan, core.Err("FILTER_UNSUPPORTED", "supported filter ops: eq, in, prefix", 422)
			}
		}
	}
	plan.requiredKeys = core.Unique(plan.requiredKeys)
	rawPrefixes = core.Unique(rawPrefixes)

	// Reconcile exact paths with prefixes in Go so SQL only runs the tightest constraint.
	if plan.hasPaths && len(rawPrefixes) > 0 {
		kept := make([]string, 0, len(plan.paths))
		for _, p := range plan.paths {
			ok := true
			for _, pref := range rawPrefixes {
				if !core.PathMatch(p, pref) {
					ok = false
					break
				}
			}
			if ok {
				kept = append(kept, p)
			}
		}
		plan.paths = kept
		if len(plan.paths) == 0 {
			plan.impossible = true
		}
	} else if !plan.hasPaths && len(rawPrefixes) > 0 {
		// Directory prefixes on '/' boundaries form a tree: collapse nested prefixes
		// to the single deepest prefix, or mark impossible if any pair is disjoint.
		deepest := strings.TrimSuffix(rawPrefixes[0], "/")
		for _, raw := range rawPrefixes[1:] {
			t := strings.TrimSuffix(raw, "/")
			switch {
			case t == deepest:
			case strings.HasPrefix(t, deepest+"/"):
				deepest = t
			case strings.HasPrefix(deepest, t+"/"):
			default:
				plan.impossible = true
			}
		}
		plan.prefix = deepest
		plan.hasPrefix = true
	}
	return plan, nil
}

func buildInClause(col string, vals []string) (string, []any) {
	if len(vals) == 1 {
		return col + "=?", []any{vals[0]}
	}
	return col + " IN(SELECT value FROM json_each(?))", []any{core.JSON(vals)}
}

// buildFieldSQLPredicates emits sound SQL pre-filters against a JSON fields column (m.fields).
// It never excludes a row that core.MatchFilter would accept; every returned row is still
// verified by core.MatchesFilters in Go to preserve exact scalar/array/type semantics.
func buildFieldSQLPredicates(col string, filters []core.Filter) (string, []any) {
	if len(filters) == 0 {
		return "", nil
	}
	var clauses []string
	var args []any
	for _, f := range filters {
		if f.Op != "eq" && f.Op != "in" {
			// 区间在 Go 中按类型复核，不能在 SQL 里按相等条件提前排除。
			continue
		}
		key := strings.TrimPrefix(f.Field, "fields.")
		if !isSafeJSONFieldKey(key) {
			continue
		}
		jp := `$."` + key + `"`
		want, ok := f.Value.([]any)
		if !ok {
			want = []any{f.Value}
		}
		allStrings := true
		strs := make([]string, 0, len(want))
		allNums := true
		nums := make([]float64, 0, len(want))
		allBools := true
		bools := make([]bool, 0, len(want))
		for _, w := range want {
			if w == nil {
				continue
			}
			switch x := w.(type) {
			case string:
				strs = append(strs, x)
				allNums = false
				allBools = false
			case int:
				if math.Abs(float64(x)) < (1 << 53) {
					nums = append(nums, float64(x))
				} else {
					allNums = false
				}
				allStrings = false
				allBools = false
			case int64:
				if math.Abs(float64(x)) < (1 << 53) {
					nums = append(nums, float64(x))
				} else {
					allNums = false
				}
				allStrings = false
				allBools = false
			case float64:
				if !math.IsNaN(x) && !math.IsInf(x, 0) && math.Abs(x) < (1<<53) {
					nums = append(nums, x)
				} else {
					allNums = false
				}
				allStrings = false
				allBools = false
			case bool:
				bools = append(bools, x)
				allStrings = false
				allNums = false
			default:
				allStrings = false
				allNums = false
				allBools = false
			}
		}
		switch {
		case allStrings && len(strs) > 0:
			strs = core.Unique(strs)
			if len(strs) == 1 {
				clauses = append(clauses, fmt.Sprintf("(json_type(%s,?)='array' OR (json_type(%s,?)='text' AND json_extract(%s,?)=?))", col, col, col))
				args = append(args, jp, jp, jp, strs[0])
			} else {
				clauses = append(clauses, fmt.Sprintf("(json_type(%s,?)='array' OR (json_type(%s,?)='text' AND json_extract(%s,?) IN(SELECT value FROM json_each(?))))", col, col, col))
				args = append(args, jp, jp, jp, core.JSON(strs))
			}
		case allNums && len(nums) > 0:
			if len(nums) == 1 {
				clauses = append(clauses, fmt.Sprintf("(json_type(%s,?)='array' OR (json_type(%s,?) IN('integer','real') AND json_extract(%s,?)=?))", col, col, col))
				args = append(args, jp, jp, jp, nums[0])
			} else {
				clauses = append(clauses, fmt.Sprintf("(json_type(%s,?)='array' OR (json_type(%s,?) IN('integer','real') AND json_extract(%s,?) IN(SELECT value FROM json_each(?))))", col, col, col))
				args = append(args, jp, jp, jp, core.JSON(nums))
			}
		case allBools && len(bools) > 0:
			hasT, hasF := false, false
			for _, b := range bools {
				if b {
					hasT = true
				} else {
					hasF = true
				}
			}
			switch {
			case hasT && hasF:
				clauses = append(clauses, fmt.Sprintf("json_type(%s,?) IN('array','true','false')", col))
				args = append(args, jp)
			case hasT:
				clauses = append(clauses, fmt.Sprintf("json_type(%s,?) IN('array','true')", col))
				args = append(args, jp)
			default:
				clauses = append(clauses, fmt.Sprintf("json_type(%s,?) IN('array','false')", col))
				args = append(args, jp)
			}
		default:
			// Even for exotic types, the key must exist and not be JSON null.
			clauses = append(clauses, fmt.Sprintf("json_type(%s,?) IS NOT NULL AND json_type(%s,?)<>'null'", col, col))
			args = append(args, jp, jp)
		}
	}
	if len(clauses) == 0 {
		return "", nil
	}
	return " AND " + strings.Join(clauses, " AND "), args
}

// buildCatalogQuery constructs an indexed query against file JOIN edition_catalog.
// Directory prefixes use a disjoint UNION ALL (exact path + B-tree range [p+"/", p+"0"))
// so SQLite uses sqlite_autoindex_file_1 without scanning unrelated sibling prefixes.
func buildCatalogQuery(cols string, plan pushdownPlan, withFieldSQL bool) (string, []any) {
	kbClause, kbArgs := buildInClause("f.kb", plan.kbs)
	extra := ""
	var extraArgs []any
	if plan.hasTitles {
		tc, ta := buildInClause("m.title", plan.titles)
		extra += " AND " + tc
		extraArgs = append(extraArgs, ta...)
	}
	if withFieldSQL && len(plan.fieldFilters) > 0 {
		fc, fa := buildFieldSQLPredicates("m.fields", plan.fieldFilters)
		extra += fc
		extraArgs = append(extraArgs, fa...)
	}
	deletedGuard := " AND NOT EXISTS(SELECT 1 FROM kb_options o WHERE o.kb=f.kb AND o.deleted=1)"

	if plan.hasPrefix && !plan.hasPaths {
		left := "SELECT " + cols + " FROM file f JOIN edition_catalog m ON m.id=f.active WHERE f.withdrawn=0 AND " + kbClause + " AND f.path=?" + extra + deletedGuard
		right := "SELECT " + cols + " FROM file f JOIN edition_catalog m ON m.id=f.active WHERE f.withdrawn=0 AND " + kbClause + " AND f.path>=? AND f.path<?" + extra + deletedGuard
		args := make([]any, 0, len(kbArgs)*2+3+len(extraArgs)*2)
		args = append(args, kbArgs...)
		args = append(args, plan.prefix)
		args = append(args, extraArgs...)
		args = append(args, kbArgs...)
		args = append(args, plan.prefix+"/", plan.prefix+"0")
		args = append(args, extraArgs...)
		// cols always starts with m.id,m.kb,m.path,... so positions 2,3 are kb,path.
		return left + " UNION ALL " + right + " ORDER BY 2,3", args
	}

	where := "f.withdrawn=0 AND " + kbClause
	args := append([]any(nil), kbArgs...)
	if plan.hasPaths {
		pc, pa := buildInClause("f.path", plan.paths)
		where += " AND " + pc
		args = append(args, pa...)
	}
	where += extra + deletedGuard
	args = append(args, extraArgs...)
	return "SELECT " + cols + " FROM file f JOIN edition_catalog m ON m.id=f.active WHERE " + where + " ORDER BY f.kb,f.path", args
}

// buildActiveQueryDocSQL constructs a direct file JOIN query_document query when only
// kb and/or path/prefix filters exist (no edition_catalog pass required).
func buildActiveQueryDocSQL(plan pushdownPlan, withWiki bool) (string, []any) {
	kbClause, kbArgs := buildInClause("f.kb", plan.kbs)
	deletedGuard := " AND NOT EXISTS(SELECT 1 FROM kb_options o WHERE o.kb=f.kb AND o.deleted=1)"
	sel := "q.kb,q.path,q.id,q.data,'' wiki_body"
	from := " FROM file f JOIN query_document q ON q.id=f.active"
	if withWiki {
		sel = "q.kb,q.path,q.id,q.data,CASE WHEN json_extract(q.data,'$.kind')='wiki' THEN json_extract(e.data,'$.body') ELSE '' END wiki_body"
		from = " FROM file f JOIN query_document q ON q.id=f.active JOIN edition e ON e.id=q.id"
	}
	if plan.hasPrefix && !plan.hasPaths {
		left := "SELECT " + sel + from + " WHERE f.withdrawn=0 AND " + kbClause + " AND f.path=?" + deletedGuard
		right := "SELECT " + sel + from + " WHERE f.withdrawn=0 AND " + kbClause + " AND f.path>=? AND f.path<?" + deletedGuard
		args := make([]any, 0, len(kbArgs)*2+3)
		args = append(args, kbArgs...)
		args = append(args, plan.prefix)
		args = append(args, kbArgs...)
		args = append(args, plan.prefix+"/", plan.prefix+"0")
		return left + " UNION ALL " + right + " ORDER BY 1,2,3", args
	}
	where := "f.withdrawn=0 AND " + kbClause
	args := append([]any(nil), kbArgs...)
	if plan.hasPaths {
		pc, pa := buildInClause("f.path", plan.paths)
		where += " AND " + pc
		args = append(args, pa...)
	}
	where += deletedGuard
	return "SELECT " + sel + from + " WHERE " + where + " ORDER BY q.kb,q.path,q.id", args
}

// ensureKnownFields verifies every requested fields.<key> exists on at least one
// active non-withdrawn document in allKBs (matching unoptimized SelectIndex / Engine.Run).
// Keys already observed in seenKeys require zero database probes.
func ensureKnownFields(c *db.Conn, allKBs []string, requiredKeys []string, seenKeys map[string]bool, st *QueryStats) error {
	if len(requiredKeys) == 0 {
		return nil
	}
	if len(allKBs) == 0 {
		return core.Err("FILTER_UNSUPPORTED", "unknown field: fields."+requiredKeys[0], 422)
	}
	kbClause, kbArgs := buildInClause("f.kb", allKBs)
	for _, key := range requiredKeys {
		if seenKeys[key] {
			continue
		}
		if st != nil {
			st.KnownFieldProbes++
		}
		var q string
		var args []any
		if isSafeJSONFieldKey(key) {
			q = "SELECT 1 FROM file f JOIN edition_catalog m ON m.id=f.active WHERE f.withdrawn=0 AND " + kbClause + " AND NOT EXISTS(SELECT 1 FROM kb_options o WHERE o.kb=f.kb AND o.deleted=1) AND json_type(m.fields,?) IS NOT NULL LIMIT 1"
			args = append(append([]any(nil), kbArgs...), `$."`+key+`"`)
		} else {
			q = "SELECT 1 FROM file f JOIN edition_catalog m ON m.id=f.active WHERE f.withdrawn=0 AND " + kbClause + " AND NOT EXISTS(SELECT 1 FROM kb_options o WHERE o.kb=f.kb AND o.deleted=1) AND EXISTS(SELECT 1 FROM json_each(m.fields) WHERE key=?) LIMIT 1"
			args = append(append([]any(nil), kbArgs...), key)
		}
		rs, err := c.Query(q, args...)
		if err != nil {
			return err
		}
		if len(rs) == 0 {
			return core.Err("FILTER_UNSUPPORTED", "unknown field: fields."+key, 422)
		}
		seenKeys[key] = true
	}
	return nil
}

func (s *Store) QueryView(ctx context.Context, kbs []string, refs []core.Ref, withWiki bool) (core.View, error) {
	return s.QueryViewFiltered(ctx, kbs, refs, nil, withWiki)
}

// ExternalScope 与 QueryView 选取同一批已发布版本。缓存仍需保留版本引用以保护历史，
// 容量检查和 trace 只需索引中的块数，无需读取 query_document.data。
func (s *Store) ExternalScope(ctx context.Context, kbs []string) (core.IndexSelection, error) {
	out := core.IndexSelection{Origin: s.Origin, Unit: "chunks"}
	st := queryStats(ctx)
	kbClause, args := buildInClause("f.kb", core.Unique(kbs))
	err := s.DB.Tx(ctx, false, func(c *db.Conn) error {
		var err error
		out.Epoch, err = epoch(c)
		if err != nil {
			return err
		}
		return c.Each(`SELECT f.kb, f.path, f.active, m.hash,
			(SELECT COUNT(*) FROM chunk WHERE edition=f.active) AS chunks
			FROM file f JOIN edition_catalog m ON m.id=f.active
			JOIN query_document q ON q.id=f.active
			WHERE f.withdrawn=0 AND `+kbClause+`
			AND NOT EXISTS(SELECT 1 FROM kb_options o WHERE o.kb=f.kb AND o.deleted=1)
			ORDER BY f.kb, f.path`, args, func(row db.Row) error {
			if st != nil {
				st.CatalogRowsScanned++
			}
			out.Total += int(db.Int(row, "chunks"))
			if err := checkQueryViewSize(len(out.Dependencies)+1, out.Total); err != nil {
				return err
			}
			out.Dependencies = append(out.Dependencies, core.Ref{Origin: s.Origin,
				KB: db.String(row, "kb"), Path: db.String(row, "path"),
				Edition: db.String(row, "active"), FileHash: db.String(row, "hash")})
			return nil
		})
	})
	return out, err
}

func checkQueryViewSize(files, chunks int) error {
	if chunks > 200000 || files > 50000 {
		return core.Err("VIEW_TOO_LARGE", "query metadata exceeds 200000 chunks or 50000 files; select fewer knowledge bases", 422)
	}
	return nil
}

// QueryViewFiltered loads compact query metadata for only the editions matching filters
// (and optional pinned refs). Single-file, directory-prefix, and fixed-edition filters
// narrow the SQL read before loading query_document chunk metadata; metadata field filters
// are evaluated against edition_catalog before materializing chunk metadata.
func (s *Store) QueryViewFiltered(ctx context.Context, kbs []string, refs []core.Ref, filters []core.Filter, withWiki bool) (core.View, error) {
	st := queryStats(ctx)
	v := core.View{Origin: s.Origin, Epoch: 0, Mode: "server", At: time.Now().UTC(), Documents: []core.Document{}, Compact: true}
	var plan pushdownPlan
	var err error
	if len(filters) > 0 {
		plan, err = compilePushdown(kbs, filters)
		if err != nil {
			return v, err
		}
	} else {
		allKBs := core.Unique(kbs)
		plan = pushdownPlan{allKBs: allKBs, kbs: allKBs, impossible: len(allKBs) == 0}
	}

	targets := map[string]core.Ref{}
	if refs != nil {
		for _, r := range refs {
			if r.Origin != s.Origin {
				return v, core.Err("REF_ORIGIN_MISMATCH", "saved scope belongs to another data origin", 409)
			}
			if !core.Subset([]string{r.KB}, kbs) {
				return v, core.Err("PERMISSION_DENIED", "saved reference outside selected knowledge bases", 403)
			}
			if prev, ok := targets[r.Edition]; ok && (prev.KB != r.KB || prev.Path != r.Path || prev.FileHash != r.FileHash) {
				return v, core.Err("REF_GONE", "inconsistent edition references", 410)
			}
			targets[r.Edition] = r
		}
	}

	err = s.DB.Tx(ctx, false, func(c *db.Conn) error {
		v.Epoch, err = epoch(c)
		if err != nil {
			return err
		}
		if refs != nil {
			return s.loadPinnedQueryView(c, targets, plan, filters, withWiki, &v, st)
		}
		if len(filters) == 0 && !withWiki && !plan.impossible {
			return s.loadCachedView(c, plan, &v, st)
		}
		return s.loadActiveQueryView(c, plan, withWiki, &v, st)
	})
	return v, err
}

func (s *Store) loadActiveQueryView(c *db.Conn, plan pushdownPlan, withWiki bool, v *core.View, st *QueryStats) error {
	if plan.impossible {
		return ensureKnownFields(c, plan.allKBs, plan.requiredKeys, map[string]bool{}, st)
	}
	// Fast path: no title or fields.* filters — query file JOIN query_document directly
	// using PK/prefix index lookup without an extra edition_catalog pass.
	if !plan.hasTitles && len(plan.fieldFilters) == 0 {
		q, args := buildActiveQueryDocSQL(plan, withWiki)
		return scanQueryDocs(c, q, args, nil, withWiki, v, st)
	}

	// Stage 1: Evaluate metadata filters on tiny edition_catalog rows (no chunk metadata).
	matchedIDs := []string{}
	err := scanActiveCatalog(c, plan, st, false, func(d core.Document) error {
		matchedIDs = append(matchedIDs, d.Edition)
		return nil
	})
	if err != nil || len(matchedIDs) == 0 {
		return err
	}
	// Stage 2: Materialize query_document chunks ONLY for matched editions.
	return loadQueryDocsByIDs(c, matchedIDs, withWiki, v, st)
}

// AggregateView 只从当前已发布的文件版目录取属性。统计不必解析整库的分块、标题和图关系。
// 有 within 时仍走原有固定文件版路径，以便对照可见块范围。
func (s *Store) AggregateView(ctx context.Context, kbs []string, filters []core.Filter) (core.View, error) {
	v := core.View{Origin: s.Origin, Mode: "server", At: time.Now().UTC(), Compact: true}
	plan, err := compilePushdown(kbs, filters)
	if err != nil {
		return v, err
	}
	err = s.DB.Tx(ctx, false, func(c *db.Conn) error {
		var er error
		if v.Epoch, er = epoch(c); er != nil {
			return er
		}
		st := queryStats(ctx)
		if plan.impossible {
			return ensureKnownFields(c, plan.allKBs, plan.requiredKeys, map[string]bool{}, st)
		}
		return scanActiveCatalog(c, plan, st, true, func(d core.Document) error {
			if len(v.Documents) >= 50000 {
				return core.Err("VIEW_TOO_LARGE", "aggregate exceeds 50000 files; narrow the filters", 422)
			}
			v.Documents = append(v.Documents, d)
			return nil
		})
	})
	return v, err
}

func scanActiveCatalog(c *db.Conn, plan pushdownPlan, st *QueryStats, withFields bool, visit func(core.Document) error) error {
	cols := "m.id,m.kb,m.path,m.hash,m.title,m.fields"
	q, args := buildCatalogQuery(cols, plan, true)
	seenKeys := map[string]bool{}
	err := c.Each(q, args, func(row db.Row) error {
		if st != nil {
			st.CatalogRowsScanned++
		}
		kb := db.String(row, "kb")
		p := db.String(row, "path")
		title := db.String(row, "title")
		var fields map[string]any
		if withFields || len(plan.fieldFilters) > 0 {
			if er := json.Unmarshal([]byte(db.String(row, "fields")), &fields); er != nil {
				return er
			}
			for name := range fields {
				seenKeys[name] = true
			}
			ok, er := core.MatchesFilters(core.Chunk{KB: kb, Path: p, Title: title, Fields: fields}, plan.fieldFilters)
			if er != nil {
				return er
			}
			if !ok {
				return nil
			}
		}
		return visit(core.Document{KB: kb, Path: p, Title: title, Fields: fields, Edition: db.String(row, "id"), FileHash: db.String(row, "hash")})
	})
	if err != nil {
		return err
	}
	return ensureKnownFields(c, plan.allKBs, plan.requiredKeys, seenKeys, st)
}

func (s *Store) loadPinnedQueryView(c *db.Conn, targets map[string]core.Ref, plan pushdownPlan, filters []core.Filter, withWiki bool, v *core.View, st *QueryStats) error {
	if len(targets) == 0 {
		if len(plan.requiredKeys) > 0 {
			return core.Err("FILTER_UNSUPPORTED", "unknown field: fields."+plan.requiredKeys[0], 422)
		}
		return nil
	}
	targetIDs := make([]string, 0, len(targets))
	for id := range targets {
		targetIDs = append(targetIDs, id)
	}
	sort.Strings(targetIDs)

	// Unfiltered pinned scope (the common reuse-scope path): load query_document directly
	// by PK without json_extract when withWiki is false.
	if len(filters) == 0 {
		idClause, idArgs := buildInClause("q.id", targetIDs)
		kbClause, kbArgs := buildInClause("q.kb", plan.allKBs)
		sel := "q.data,'' wiki_body"
		if withWiki {
			sel = "q.data,CASE WHEN json_extract(q.data,'$.kind')='wiki' THEN json_extract(e.data,'$.body') ELSE '' END wiki_body"
		}
		q := "SELECT " + sel + " FROM query_document q JOIN edition e ON e.id=q.id JOIN file f ON f.kb=q.kb AND f.path=q.path WHERE f.withdrawn=0 AND " + kbClause + " AND " + idClause + " AND e.state IN('active','retired') AND NOT EXISTS(SELECT 1 FROM kb_options o WHERE o.kb=q.kb AND o.deleted=1) ORDER BY q.kb,q.path,q.id"
		args := make([]any, 0, len(kbArgs)+len(idArgs))
		args = append(args, kbArgs...)
		args = append(args, idArgs...)
		return scanQueryDocs(c, q, args, targets, withWiki, v, st)
	}

	// Filtered pinned scope: validate EVERY ref via lightweight edition_catalog first
	// (preserving REF_GONE / withdrawn / deleted-KB / unknown-field checks across the
	// entire pinned scope), then materialize query_document chunks ONLY for refs passing filters.
	idClause, idArgs := buildInClause("m.id", targetIDs)
	kbClause, kbArgs := buildInClause("m.kb", plan.allKBs)
	q := "SELECT m.id,m.kb,m.path,m.hash,m.title,m.fields FROM edition_catalog m JOIN edition e ON e.id=m.id JOIN file f ON f.kb=m.kb AND f.path=m.path WHERE f.withdrawn=0 AND " + kbClause + " AND " + idClause + " AND e.state IN('active','retired') AND NOT EXISTS(SELECT 1 FROM kb_options o WHERE o.kb=m.kb AND o.deleted=1) ORDER BY m.kb,m.path,m.id"
	args := make([]any, 0, len(kbArgs)+len(idArgs))
	args = append(args, kbArgs...)
	args = append(args, idArgs...)

	seen := map[string]bool{}
	seenKeys := map[string]bool{}
	matchedIDs := []string{}
	needFields := len(plan.requiredKeys) > 0
	err := c.Each(q, args, func(row db.Row) error {
		if st != nil {
			st.CatalogRowsScanned++
		}
		id := db.String(row, "id")
		kb := db.String(row, "kb")
		p := db.String(row, "path")
		hash := db.String(row, "hash")
		r := targets[id]
		if r.KB != kb || r.Path != p || r.FileHash != hash {
			return core.Err("REF_GONE", "saved edition identity mismatch", 410)
		}
		seen[id] = true
		var fields map[string]any
		if needFields {
			if er := json.Unmarshal([]byte(db.String(row, "fields")), &fields); er != nil {
				return er
			}
			for name := range fields {
				seenKeys[name] = true
			}
		}
		if plan.impossible {
			return nil
		}
		ok, er := core.MatchesFilters(core.Chunk{KB: kb, Path: p, Title: db.String(row, "title"), Fields: fields}, filters)
		if er != nil {
			return er
		}
		if ok {
			matchedIDs = append(matchedIDs, id)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(seen) != len(targets) {
		return core.Err("REF_GONE", "saved scope edition unavailable or withdrawn", 410)
	}
	for _, key := range plan.requiredKeys {
		if !seenKeys[key] {
			return core.Err("FILTER_UNSUPPORTED", "unknown field: fields."+key, 422)
		}
	}
	if len(matchedIDs) == 0 {
		return nil
	}
	return loadQueryDocsByIDs(c, matchedIDs, withWiki, v, st)
}

func loadQueryDocsByIDs(c *db.Conn, ids []string, withWiki bool, v *core.View, st *QueryStats) error {
	idClause, idArgs := buildInClause("q.id", ids)
	if !withWiki {
		q := "SELECT q.data,'' wiki_body FROM query_document q WHERE " + idClause + " ORDER BY q.kb,q.path,q.id"
		return scanQueryDocs(c, q, idArgs, nil, false, v, st)
	}
	q := "SELECT q.data,CASE WHEN json_extract(q.data,'$.kind')='wiki' THEN json_extract(e.data,'$.body') ELSE '' END wiki_body FROM query_document q JOIN edition e ON e.id=q.id WHERE " + idClause + " ORDER BY q.kb,q.path,q.id"
	return scanQueryDocs(c, q, idArgs, nil, true, v, st)
}

func scanQueryDocs(c *db.Conn, query string, args []any, targets map[string]core.Ref, withWiki bool, v *core.View, st *QueryStats) error {
	return scanQueryDocsCached(c, query, args, targets, withWiki, v, st, nil)
}

func scanQueryDocsCached(c *db.Conn, query string, args []any, targets map[string]core.Ref, withWiki bool, v *core.View, st *QueryStats, cache *compactRead) error {
	seen := map[string]bool{}
	chunks := 0
	err := c.Each(query, args, func(row db.Row) error {
		raw := db.String(row, "data")
		if st != nil {
			st.QueryBytesRead += len(raw)
		}
		d, err := cache.decode(raw, st)
		if err != nil {
			return err
		}
		if targets != nil {
			r := targets[d.Edition]
			if r.KB != d.KB || r.Path != d.Path || r.FileHash != d.FileHash {
				return core.Err("REF_GONE", "saved edition identity mismatch", 410)
			}
			seen[d.Edition] = true
		}
		if withWiki {
			d.Body = db.String(row, "wiki_body")
		}
		chunks += len(d.Chunks)
		// Explicit capacity, independent of result-window capacity. No partial
		// metadata View is ever returned as a complete source range.
		if err := checkQueryViewSize(len(v.Documents)+1, chunks); err != nil {
			return err
		}
		if st != nil {
			st.QueryDocsLoaded++
			st.ChunksMaterialized += len(d.Chunks)
		}
		v.Documents = append(v.Documents, d)
		return nil
	})
	if err != nil {
		return err
	}
	if targets != nil && len(seen) != len(targets) {
		return core.Err("REF_GONE", "saved scope edition unavailable or withdrawn", 410)
	}
	return nil
}

// 与块 JSON 一起写入。保留 float64 精度，旧库没有副本时仍按原值参与同一次排序。
func encodeVector(values []float64) []byte {
	b := make([]byte, len(values)*8)
	for i, v := range values {
		binary.LittleEndian.PutUint64(b[i*8:], math.Float64bits(v))
	}
	return b
}

// VectorTop performs exact cosine on one vector at a time. Model calls happen
// before this function, outside SQLite transactions. A query may be O(N) CPU,
// but no full corpus of text/vector arrays is retained by the Go process.
func (s *Store) VectorTop(ctx context.Context, v core.View, vector []float64, limit int) ([]core.Ranked, error) {
	ids := []string{}
	expected := map[string]string{}
	for _, d := range v.Documents {
		for _, ch := range d.Chunks {
			ids = append(ids, ch.ID)
			expected[ch.ID] = ch.Generation
		}
	}
	top := core.RankWindow{Limit: limit}
	seen := 0
	err := s.DB.Tx(ctx, false, func(c *db.Conn) error {
		ep, err := epoch(c)
		if err != nil {
			return err
		}
		if ep != v.Epoch {
			return core.Err("VIEW_INVALIDATED", "source withdrawn before vector read", 409)
		}
		if len(ids) == 0 {
			return nil
		}
		idClause, idArgs := buildInClause("ch.id", ids)
		// COALESCE 按行短路。已有投影的块不解析 JSON，旧块无需在查询时写库。
		scratch := make([]float64, len(vector))
		return c.Each(`SELECT ch.id,
			COALESCE(cv.data,json_extract(ch.data,'$.vector')) vector,
			COALESCE(cv.generation,json_extract(ch.data,'$.generation')) generation
			FROM chunk ch JOIN edition e ON e.id=ch.edition
			JOIN file f ON f.kb=ch.kb AND f.path=ch.path
			LEFT JOIN chunk_vector_f64 cv ON cv.id=ch.id
			WHERE `+idClause+` AND f.withdrawn=0 AND e.state IN('active','retired') ORDER BY ch.id`, idArgs, func(row db.Row) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			id := db.String(row, "id")
			if db.String(row, "generation") != expected[id] {
				return core.Err("MODEL_MISMATCH", "stored vector generation changed", 409)
			}
			var value []float64
			if data, ok := row["vector"].([]byte); ok {
				if len(data) != 8*len(vector) {
					return core.Err("MODEL_MISMATCH", "stored vector dimensions differ", 409)
				}
				value = scratch
				for i := range value {
					value[i] = math.Float64frombits(binary.LittleEndian.Uint64(data[i*8:]))
				}
			} else if err := json.Unmarshal([]byte(db.String(row, "vector")), &value); err != nil {
				return core.Err("MODEL_MISMATCH", "vector projection missing or invalid", 409)
			}
			score, err := core.Cosine(vector, value)
			if err != nil {
				return err
			}
			top.Add(core.Ranked{ID: id, Score: score})
			seen++
			return nil
		})
	})
	if err == nil && seen != len(ids) {
		err = core.Err("REF_GONE", "vector scope lost one or more immutable chunks", 410)
	}
	return top.Sorted(), err
}
