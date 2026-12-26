package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"regexp"
	"time"

	"github.com/BlueSkyXN/XRAG/core"
)

// Only the process operator can bind a KB to a local libpq service. Neither
// provider JSON nor search requests can select a command, DSN, table or SQL.
var pgService = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,62}$`)
var pgID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
var pgSlots = make(chan struct{}, 4)

func ValidPGService(name string) bool { return pgService.MatchString(name) }

type pgResponse struct {
	Matched *int `json:"matched"`
	Hits    []struct {
		ID    string   `json:"id"`
		Score *float64 `json:"score"`
	} `json:"hits"`
}

// pgOutput caps stdout even if the service has been misconfigured.
type pgOutput struct{ buf bytes.Buffer }

func (o *pgOutput) Write(p []byte) (int, error) {
	if o.buf.Len()+len(p) > 128<<10 {
		return 0, fmt.Errorf("pgvector output too large")
	}
	return o.buf.Write(p)
}

func runPSQL(ctx context.Context, service string, sql io.Reader, timeout time.Duration) ([]byte, error) {
	if !ValidPGService(service) {
		return nil, core.Err("INVALID_ARGUMENT", "pgvector requires a local libpq service name", 400)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case pgSlots <- struct{}{}:
		defer func() { <-pgSlots }()
	case <-ctx.Done():
		return nil, core.Err("BACKEND_UNAVAILABLE", "pgvector request timed out while queued", 503)
	}
	cmd := exec.CommandContext(ctx, "psql", "-X", "-q", "-w", "-A", "-t", "-v", "ON_ERROR_STOP=1", "--dbname", "service="+service, "--file", "-")
	cmd.Env = append(os.Environ(), "PGCLIENTENCODING=UTF8", "PGCONNECT_TIMEOUT=5")
	out := &pgOutput{}
	cmd.Stdin, cmd.Stdout = sql, out
	// psql diagnostics can contain connection details, input rows or SQL.
	if err := cmd.Run(); err != nil {
		return nil, core.Err("BACKEND_UNAVAILABLE", "pgvector command failed or timed out. Check psql, service, role and xrag.vector_chunk", 503)
	}
	return out.buf.Bytes(), nil
}

func pgVectorOK(vec []float64) bool {
	if len(vec) < 1 || len(vec) > 8192 {
		return false
	}
	nonzero := false
	for _, x := range vec {
		if math.IsNaN(x) || math.Abs(x) > math.MaxFloat32 {
			return false
		}
		nonzero = nonzero || float32(x) != 0
	}
	return nonzero
}

// SyncPGVector replaces exactly one (origin, KB) inside one transaction. The
// caller supplies an active SQLite snapshot. Preview never starts psql.
func SyncPGVector(ctx context.Context, service, kb string, v core.View, confirm bool) (int, error) {
	if !ValidPGService(service) || !core.ValidKB(kb) || !pgID.MatchString(v.Origin) || v.Compact {
		return 0, core.Err("INVALID_ARGUMENT", "pgvector sync requires a service, KB and full published view", 400)
	}
	var sql bytes.Buffer
	fmt.Fprintf(&sql, `BEGIN;
SET TRANSACTION ISOLATION LEVEL SERIALIZABLE;
SET LOCAL search_path = pg_catalog;
SET LOCAL statement_timeout = '90s';
SET LOCAL lock_timeout = '5s';
DELETE FROM xrag.vector_chunk WHERE origin_id='%s' AND kb='%s';
COPY xrag.vector_chunk (origin_id,kb,edition_id,chunk_id,generation,embedding) FROM STDIN;
`, v.Origin, kb)
	count, size := 0, sql.Len()
	seen := map[string]bool{}
	dims := map[string]int{}
	for _, d := range v.Documents {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if d.KB != kb || !pgID.MatchString(d.Edition) {
			return 0, core.Err("MODEL_MISMATCH", "invalid pgvector document binding", 409)
		}
		for _, ch := range d.Chunks {
			if ch.Generation == "" || ch.VectorState == "failed" {
				continue
			}
			if ch.KB != kb || ch.Edition != d.Edition || !pgID.MatchString(ch.ID) || !pgID.MatchString(ch.Generation) ||
				!pgVectorOK(ch.Vector) || seen[ch.ID] || (dims[ch.Generation] != 0 && dims[ch.Generation] != len(ch.Vector)) {
				return 0, core.Err("MODEL_MISMATCH", "invalid pgvector chunk or embedding. Rebuild the vector projection", 409)
			}
			dims[ch.Generation], seen[ch.ID] = len(ch.Vector), true
			vec, _ := json.Marshal(ch.Vector)
			size += len(v.Origin) + len(kb) + len(d.Edition) + len(ch.ID) + len(ch.Generation) + len(vec) + 6
			if size > 128<<20 {
				return 0, core.Err("RESULT_TOO_LARGE", "pgvector transfer exceeds 128 MiB. Split the knowledge base", 422)
			}
			if confirm {
				fmt.Fprintf(&sql, "%s\t%s\t%s\t%s\t%s\t%s\n", v.Origin, kb, d.Edition, ch.ID, ch.Generation, vec)
			}
			count++
		}
	}
	if !confirm {
		return count, nil
	}
	fmt.Fprintf(&sql, `\.
DO $$ BEGIN
    IF (SELECT count(*) FROM xrag.vector_chunk WHERE origin_id='%s' AND kb='%s') <> %d THEN
        RAISE EXCEPTION 'pgvector mirror row count mismatch';
    END IF;
END; $$;
COMMIT;
SELECT %d;
`, v.Origin, kb, count, count)
	out, err := runPSQL(ctx, service, &sql, 2*time.Minute)
	if err != nil {
		return 0, err
	}
	if string(bytes.TrimSpace(out)) != fmt.Sprint(count) {
		return 0, core.Err("MODEL_MISMATCH", "pgvector row count mismatch. Verify the writer can see the entire target KB", 409)
	}
	return count, nil
}

// PGVectorTop scores one embedding generation. The join limits the candidate
// set before ranking. A partial mirror cannot yield a successful partial top K.
func PGVectorTop(ctx context.Context, service, kb, gen string, v core.View, vec []float64) ([]core.Ranked, error) {
	if !ValidPGService(service) || !core.ValidKB(kb) || !pgID.MatchString(v.Origin) || !pgID.MatchString(gen) || !pgVectorOK(vec) {
		return nil, core.Err("MODEL_MISMATCH", "invalid pgvector scope or query vector", 409)
	}
	ids := make(map[string]string)
	for _, d := range v.Documents {
		if d.KB != kb || !pgID.MatchString(d.Edition) {
			return nil, core.Err("MODEL_MISMATCH", "pgvector document outside requested KB", 409)
		}
		for _, ch := range d.Chunks {
			if ch.KB != kb || ch.Edition != d.Edition || ch.Generation != gen || !pgID.MatchString(ch.ID) || ids[ch.ID] != "" {
				return nil, core.Err("MODEL_MISMATCH", "invalid or duplicate pgvector candidate binding", 409)
			}
			ids[ch.ID] = d.Edition
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	// Identifiers above are restricted to ASCII slugs. JSON here contains
	// only those slugs and finite numbers. No user text is sent to psql.
	scope, _ := json.Marshal(ids)
	vector, _ := json.Marshal(vec)
	var sql bytes.Buffer
	fmt.Fprintf(&sql, `BEGIN READ ONLY;
SET LOCAL search_path = pg_catalog;
SET LOCAL statement_timeout = '12s';
WITH scoped AS MATERIALIZED (
    SELECT v.chunk_id AS id, v.embedding
    FROM xrag.vector_chunk v
    JOIN jsonb_each_text('%s'::jsonb) s ON s.key=v.chunk_id AND s.value=v.edition_id
    WHERE v.origin_id='%s' AND v.kb='%s' AND v.generation='%s'
      AND public.vector_dims(v.embedding)=%d
), ranked AS (
    SELECT id, 1 - (embedding OPERATOR(public.<=>) '%s'::public.vector) AS score
    FROM scoped ORDER BY score DESC, id COLLATE "C" LIMIT 200
)
SELECT json_build_object('matched',(SELECT count(*) FROM scoped),
                         'hits',COALESCE((SELECT json_agg(r) FROM ranked r),'[]'::json));
COMMIT;
`, scope, v.Origin, kb, gen, len(vec), vector)
	out, err := runPSQL(ctx, service, &sql, 18*time.Second)
	if err != nil {
		return nil, err
	}
	return decodePGRanks(ids, out)
}

func decodePGRanks(ids map[string]string, raw []byte) ([]core.Ranked, error) {
	invalid := core.Err("BACKEND_UNAVAILABLE", "pgvector returned an invalid or out-of-scope ranking", 503)
	var res pgResponse
	if json.Unmarshal(raw, &res) != nil || res.Matched == nil || *res.Matched < 0 || *res.Matched > len(ids) || res.Hits == nil || len(res.Hits) != min(*res.Matched, 200) {
		return nil, invalid
	}
	seen := map[string]bool{}
	rs := make([]core.Ranked, 0, len(res.Hits))
	for _, hit := range res.Hits {
		if ids[hit.ID] == "" || seen[hit.ID] || hit.Score == nil || math.Abs(*hit.Score) > 1.00001 {
			return nil, invalid
		}
		seen[hit.ID] = true
		rs = append(rs, core.Ranked{ID: hit.ID, Score: *hit.Score})
	}
	if *res.Matched != len(ids) {
		return nil, core.Err("PGVECTOR_STALE", "refresh pgvector with pgvector-sync for the active view", 409)
	}
	SortRanks(rs)
	return rs, nil
}
