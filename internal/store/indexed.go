package store

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/BlueSkyXN/XRAG/core"
	db "github.com/BlueSkyXN/XRAG/internal/sqlite"
)

// Catalogs keep large bodies/vectors out of the metadata scan. They are updated
// in the same SQLite transaction as their immutable edition/chunk records.
var iteration6Schema = []string{
	`CREATE TABLE IF NOT EXISTS edition_catalog(id TEXT PRIMARY KEY,kb TEXT NOT NULL,path TEXT NOT NULL,hash TEXT NOT NULL,title TEXT NOT NULL,fields TEXT NOT NULL,dictionary TEXT NOT NULL,kind TEXT NOT NULL)`,
	`CREATE INDEX IF NOT EXISTS edition_catalog_kb ON edition_catalog(kb,path)`,
	`CREATE TABLE IF NOT EXISTS chunk_catalog(id TEXT PRIMARY KEY,edition TEXT NOT NULL,kb TEXT NOT NULL,path TEXT NOT NULL,start INTEGER NOT NULL,end INTEGER NOT NULL,line_start INTEGER NOT NULL,line_end INTEGER NOT NULL)`,
	`CREATE INDEX IF NOT EXISTS chunk_catalog_edition ON chunk_catalog(edition,id)`,
	`CREATE INDEX IF NOT EXISTS chunk_edition_lookup ON chunk(edition,id)`,
	`CREATE INDEX IF NOT EXISTS edition_kb_lookup ON edition(kb,path,state)`,
	`CREATE TRIGGER IF NOT EXISTS edition_catalog_insert AFTER INSERT ON edition BEGIN INSERT OR REPLACE INTO edition_catalog VALUES(new.id,new.kb,new.path,new.hash,COALESCE(json_extract(new.data,'$.title'),''),COALESCE(json_extract(new.data,'$.fields'),'{}'),COALESCE(json_extract(new.data,'$.dictionary'),'[]'),COALESCE(json_extract(new.data,'$.kind'),'')); END`,
	`CREATE TRIGGER IF NOT EXISTS edition_catalog_update AFTER UPDATE OF data ON edition BEGIN INSERT OR REPLACE INTO edition_catalog VALUES(new.id,new.kb,new.path,new.hash,COALESCE(json_extract(new.data,'$.title'),''),COALESCE(json_extract(new.data,'$.fields'),'{}'),COALESCE(json_extract(new.data,'$.dictionary'),'[]'),COALESCE(json_extract(new.data,'$.kind'),'')); END`,
	`CREATE TRIGGER IF NOT EXISTS edition_catalog_delete AFTER DELETE ON edition BEGIN DELETE FROM edition_catalog WHERE id=old.id; END`,
	`CREATE TRIGGER IF NOT EXISTS chunk_catalog_insert AFTER INSERT ON chunk BEGIN INSERT OR REPLACE INTO chunk_catalog VALUES(new.id,new.edition,new.kb,new.path,COALESCE(json_extract(new.data,'$.char_start'),0),COALESCE(json_extract(new.data,'$.char_end'),0),COALESCE(json_extract(new.data,'$.line_start'),0),COALESCE(json_extract(new.data,'$.line_end'),0)); END`,
	`CREATE TRIGGER IF NOT EXISTS chunk_catalog_delete AFTER DELETE ON chunk BEGIN DELETE FROM chunk_catalog WHERE id=old.id; END`,
}

func (s *Store) OriginID() string { return s.Origin }
func (s *Store) CurrentReference(ctx context.Context, kb, path string) (core.Ref, error) {
	r := core.Ref{Origin: s.Origin, KB: kb, Path: path}
	err := s.DB.Do(ctx, func(c *db.Conn) error {
		rs, e := c.Query(`SELECT e.id,e.hash FROM file f JOIN edition_catalog e ON e.id=f.active WHERE f.kb=? AND f.path=? AND f.withdrawn=0`, kb, path)
		if e != nil {
			return e
		}
		if len(rs) != 1 {
			return core.Err("REF_GONE", "file is not published", 410)
		}
		r.Edition = db.String(rs[0], "id")
		r.FileHash = db.String(rs[0], "hash")
		return nil
	})
	return r, err
}

func parseFieldsJSON(raw string) (map[string]any, error) {
	if raw == "" || raw == "{}" {
		return map[string]any{}, nil
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]any{}
	}
	return out, nil
}

// unicode61 会把 API_KEY、API-KEY 和 API KEY 拆成相同的词。严格查询在
// 计数和截断前用原有 fts.tokens 复核完整标识符，普通查询无需读取该列。
func strictIdentifierFilter(q string) (string, []any) {
	if !strings.ContainsAny(q, "._-") && strings.IndexFunc(q, unicode.IsDigit) < 0 {
		return "", nil
	}
	var ids []string
	for _, term := range core.Terms(q, true) {
		term = strings.TrimRight(term, ".-")
		// 纯数字也要核对完整词元，unicode61 会从 E-203 和 203.1 中拆出 203。
		if strings.ContainsAny(term, "._-") || strings.IndexFunc(term, unicode.IsDigit) >= 0 {
			ids = append(ids, term)
		}
	}
	if len(ids) == 0 {
		return "", nil
	}
	// 存量词元以空格分隔，句末标点可能留在词尾。只有疑似 Markdown 强调时
	// 才读取原文核实成对的下划线，避免把 API_KEY_、API_KEY_BACKUP 当成 API_KEY。
	return `NOT EXISTS (
		SELECT 1 FROM json_each(?) AS wanted
		WHERE instr(' ' || fts.tokens || ' ', ' ' || wanted.value || ' ') = 0
		AND (
			instr(' ' || fts.tokens, ' ' || wanted.value) = 0 OR NOT EXISTS (
				SELECT 1 FROM json_each('[' || replace(json_quote(fts.tokens), ' ', '","') || ']') AS token
				WHERE rtrim(token.value, '.-') = wanted.value
				   OR (rtrim(token.value, '.-') IN (wanted.value || '_', wanted.value || '__')
				       AND EXISTS (
						SELECT 1 FROM chunk c WHERE c.id = fts.chunk_id
						AND lower(' ' || json_extract(c.data,'$.title') || ' ' || json_extract(c.data,'$.text') || ' ')
						    GLOB '*[^a-z0-9_]' || substr(rtrim(token.value, '.-'), length(wanted.value)+1) ||
						         rtrim(token.value, '.-') || '[^a-z0-9_]*'
				       ))
			)
		)
	)`, []any{core.JSON(core.Unique(ids))}
}

// SQLite 可以把独立的 AND 条件提前到 chunk_catalog 连接之前。
// 用 CASE 保证只对选中的文件版本或范围内的块执行编号复核。
func scopedMatch(scope, guard string) string {
	if guard == "" {
		return scope
	}
	return "CASE WHEN " + scope + " THEN " + guard + " ELSE 0 END"
}

func (s *Store) SelectIndex(ctx context.Context, action string, q core.Request, limit int) (core.IndexSelection, error) {
	st := queryStats(ctx)
	out := core.IndexSelection{Origin: s.Origin, Items: []core.Item{}, Dependencies: []core.Ref{}, Unit: "chunks"}
	if action == "files.tree" {
		out.Unit = "files"
	}
	if action == "search.keyword" {
		if _, e := core.FTSQuery(q.Q); e != nil {
			return out, e
		}
	}
	if q.PerFile < 0 {
		return out, core.Err("INVALID_ARGUMENT", "per_file cannot be negative", 400)
	}
	plan, err := compilePushdown(q.Kbs, q.Filters)
	if err != nil {
		return out, err
	}

	type indexedDoc struct {
		doc           core.Document
		fieldsRaw     string
		fieldsDecoded bool
	}
	type dictEntry struct {
		key   string
		words []string
	}

	err = s.DB.Tx(ctx, false, func(c *db.Conn) error {
		var e error
		out.Epoch, e = epoch(c)
		if e != nil {
			return e
		}
		groups := map[string][]string{}
		words := map[string][]string{}
		docs := map[string]*indexedDoc{}
		seenKeys := map[string]bool{}
		dictCache := map[string]dictEntry{}
		isTree := action == "files.tree"
		needFieldEval := len(plan.fieldFilters) > 0

		if !plan.impossible {
			cols := "m.id,m.kb,m.path,m.hash,m.title,m.fields"
			if !isTree {
				cols += ",m.dictionary"
			}
			sqlQuery, sqlArgs := buildCatalogQuery(cols, plan, true)
			// Only catalog records matching pushed-down predicates are scanned, never edition.data.
			e = c.Each(sqlQuery, sqlArgs, func(row db.Row) error {
				if st != nil {
					st.CatalogRowsScanned++
				}
				d := core.Document{
					KB:       db.String(row, "kb"),
					Path:     db.String(row, "path"),
					Edition:  db.String(row, "id"),
					FileHash: db.String(row, "hash"),
					Title:    db.String(row, "title"),
				}
				fieldsRaw := db.String(row, "fields")
				fieldsDecoded := false
				if needFieldEval {
					var er error
					d.Fields, er = parseFieldsJSON(fieldsRaw)
					if er != nil {
						return er
					}
					fieldsDecoded = true
					for name := range d.Fields {
						seenKeys[name] = true
					}
					ok, er := core.MatchesFilters(core.Chunk{KB: d.KB, Path: d.Path, Title: d.Title, Fields: d.Fields}, plan.fieldFilters)
					if er != nil {
						return er
					}
					if !ok {
						return nil
					}
				}

				ref := core.Ref{Origin: s.Origin, KB: d.KB, Path: d.Path, Edition: d.Edition, FileHash: d.FileHash}
				out.Dependencies = append(out.Dependencies, ref)
				if isTree {
					if len(out.Items) < limit {
						if !fieldsDecoded {
							var er error
							d.Fields, er = parseFieldsJSON(fieldsRaw)
							if er != nil {
								return er
							}
						}
						out.Items = append(out.Items, core.Item{
							Kind:     "file",
							KB:       d.KB,
							Path:     d.Path,
							Title:    d.Title,
							Edition:  d.Edition,
							FileHash: d.FileHash,
							Ref:      core.EncodeRef(ref),
							Fields:   d.Fields,
						})
					}
					return nil
				}

				rawDict := db.String(row, "dictionary")
				de, ok := dictCache[rawDict]
				if !ok {
					var dict []string
					if rawDict == "" || rawDict == "[]" {
						dict = []string{}
					} else if er := json.Unmarshal([]byte(rawDict), &dict); er != nil {
						return er
					}
					de = dictEntry{key: core.Hash(dict), words: dict}
					dictCache[rawDict] = de
				}
				docs[d.Edition] = &indexedDoc{doc: d, fieldsRaw: fieldsRaw, fieldsDecoded: fieldsDecoded}
				groups[de.key] = append(groups[de.key], d.Edition)
				words[de.key] = de.words
				return nil
			})
			if e != nil {
				return e
			}
		}

		if err := ensureKnownFields(c, plan.allKBs, plan.requiredKeys, seenKeys, st); err != nil {
			return err
		}

		if isTree {
			out.Total = len(out.Dependencies)
			out.SelectedTotal = out.Total
			return nil
		}

		groupKeys := make([]string, 0, len(groups))
		for k := range groups {
			groupKeys = append(groupKeys, k)
		}
		sort.Strings(groupKeys)

		guard, guardArgs := strictIdentifierFilter(q.Q)
		matchedFiles := 0
		for _, k := range groupKeys {
			editions := groups[k]
			expression, er := core.DictionaryQuery(q.Q, words[k])
			if er != nil {
				return er
			}
			// Unary + on ck.edition prevents SQLite from choosing chunk_catalog_edition(edition,id)
			// as an outer loop or repeated probe; instead it scans FTS once and probes ck.id PK
			// with a Bloom filter on editions.
			var scope string
			var args []any
			if len(editions) == 1 {
				scope = `+ck.edition=?`
				args = []any{expression, editions[0]}
			} else {
				scope = `+ck.edition IN(SELECT value FROM json_each(?))`
				args = []any{expression, core.JSON(editions)}
			}

			join := ` FROM fts JOIN chunk_catalog ck ON ck.id=fts.chunk_id WHERE fts MATCH ? AND ` + scopedMatch(scope, guard)
			args = append(args, guardArgs...)
			hitLimit := limit <= 0
			groupTotal := 0
			groupSelected := 0
			groupItems := []core.Item{}
			counts := map[string]int{}
			if limit > 0 {
				stop := errors.New("selected enough")
				if st != nil {
					st.FTSQueriesRun++
				}
				er = c.Each(`SELECT ck.id,ck.edition,ck.line_start,ck.line_end,bm25(fts) score`+join+` ORDER BY score,ck.id`, args, func(row db.Row) error {
					if st != nil {
						st.FTSScannedRows++
					}
					if len(groupItems) >= limit {
						hitLimit = true
						return stop
					}
					ed := db.String(row, "edition")
					groupTotal++
					if q.PerFile > 0 && counts[ed] >= q.PerFile {
						return nil
					}
					counts[ed]++
					groupSelected++
					entry := docs[ed]
					if !entry.fieldsDecoded {
						var ferr error
						entry.doc.Fields, ferr = parseFieldsJSON(entry.fieldsRaw)
						if ferr != nil {
							return ferr
						}
						entry.fieldsDecoded = true
					}
					d := entry.doc
					r := core.Ref{Origin: s.Origin, KB: d.KB, Path: d.Path, Edition: ed, FileHash: d.FileHash, ChunkID: db.String(row, "id")}
					it := core.Item{
						Kind:      "chunk",
						ID:        r.ChunkID,
						ChunkID:   r.ChunkID,
						KB:        d.KB,
						Path:      d.Path,
						Edition:   ed,
						FileHash:  d.FileHash,
						Title:     d.Title,
						Fields:    d.Fields,
						Ref:       core.EncodeRef(r),
						Score:     -db.Float(row, "score"),
						Ranking:   "bm25",
						LineStart: int(db.Int(row, "line_start")),
						LineEnd:   int(db.Int(row, "line_end")),
					}
					groupItems = append(groupItems, it)
					return nil
				})
				if er != nil && !errors.Is(er, stop) {
					return er
				}
			}

			if !hitLimit {
				out.Total += groupTotal
				out.SelectedTotal += groupSelected
				matchedFiles += len(counts)
			} else {
				if st != nil {
					st.FTSQueriesRun++
				}
				aggregate := "SELECT COUNT(*) n"
				if q.CountBy == "files" {
					aggregate += ",COUNT(DISTINCT ck.edition) files"
				}
				rs, er := c.Query(aggregate+join, args...)
				if er != nil {
					return er
				}
				n := int(db.Int(rs[0], "n"))
				out.Total += n
				if q.CountBy == "files" {
					matchedFiles += int(db.Int(rs[0], "files"))
				}
				if q.PerFile > 0 {
					if st != nil {
						st.FTSQueriesRun++
					}
					rs, er = c.Query(`SELECT COALESCE(SUM(MIN(n,?)),0) n FROM(SELECT COUNT(*) n`+join+` GROUP BY ck.edition)`, append([]any{q.PerFile}, args...)...)
					if er != nil {
						return er
					}
					out.SelectedTotal += int(db.Int(rs[0], "n"))
				} else {
					out.SelectedTotal += n
				}
			}
			out.Items = append(out.Items, groupItems...)
		}
		// 每个文件版仅属于一个词典组。Total/SelectedTotal 保持块数，供窗口和裁剪判断。
		if q.CountBy == "files" {
			metric := core.Count(matchedFiles, "files", "corpus")
			out.Metric = &metric
		}
		sort.Slice(out.Items, func(i, j int) bool {
			if out.Items[i].Score == out.Items[j].Score {
				return out.Items[i].ChunkID < out.Items[j].ChunkID
			}
			return out.Items[i].Score > out.Items[j].Score
		})
		if len(out.Items) > limit {
			out.Items = out.Items[:limit]
		}
		return nil
	})
	return out, err
}

func (s *Store) HydrateItems(ctx context.Context, items []core.Item) ([]core.Item, error) {
	out := append([]core.Item(nil), items...)
	err := s.DB.Tx(ctx, false, func(c *db.Conn) error {
		for i, it := range out {
			if it.External != nil || (it.Kind != "chunk" && it.Kind != "file" && it.Kind != "wiki") {
				continue
			}
			r, e := core.DecodeRef(it.Ref)
			if e != nil {
				return e
			}
			if r.Origin != s.Origin {
				return core.Err("REF_ORIGIN_MISMATCH", "different origin", 409)
			}
			rows, e := c.Query("SELECT withdrawn FROM file WHERE kb=? AND path=?", r.KB, r.Path)
			if e != nil {
				return e
			}
			if len(rows) != 1 || db.Int(rows[0], "withdrawn") != 0 {
				return core.Err("REF_WITHDRAWN", "source no longer available", 410)
			}
			if it.Kind == "file" {
				continue
			}
			rows, e = c.Query(`SELECT json_remove(c.data,'$.vector') data FROM chunk c JOIN edition ed ON ed.id=c.edition WHERE c.id=? AND c.edition=? AND c.kb=? AND c.path=? AND ed.hash=? AND ed.state NOT IN('staging','aborted')`, r.ChunkID, r.Edition, r.KB, r.Path, r.FileHash)
			if e != nil {
				return e
			}
			if len(rows) != 1 {
				return core.Err("REF_GONE", "saved chunk version unavailable", 410)
			}
			var ch core.Chunk
			if e = json.Unmarshal([]byte(db.String(rows[0], "data")), &ch); e != nil {
				return e
			}
			got := core.ChunkItem(ch, s.Origin)
			got.Kind = it.Kind
			got.Score = it.Score
			got.Ranking = it.Ranking
			got.Routes = it.Routes
			if it.CharEnd > it.CharStart {
				// 取回块正文时保留笔记检索定位到的行和原文区间。
				got.LineStart, got.LineEnd = it.LineStart, it.LineEnd
				got.CharStart, got.CharEnd = it.CharStart, it.CharEnd
				got.Refs = it.Refs
			}
			out[i] = got
		}
		return nil
	})
	return out, err
}

func (s *Store) ViewFromReferences(ctx context.Context, refs []core.Ref) (core.View, error) {
	v := core.View{Origin: s.Origin, Mode: "server", At: time.Now().UTC(), Documents: []core.Document{}}
	var e error
	v.Epoch, e = s.Epoch(ctx)
	if e != nil {
		return v, e
	}
	seen := map[string]bool{}
	for _, r := range refs {
		if seen[r.Edition] {
			continue
		}
		seen[r.Edition] = true
		r.ChunkID = ""
		d, _, _, er := s.Read(ctx, r)
		if er != nil {
			return v, er
		}
		v.Documents = append(v.Documents, d)
	}
	after, e := s.Epoch(ctx)
	if e != nil {
		return v, e
	}
	if after != v.Epoch {
		return v, core.Err("VIEW_INVALIDATED", "source withdrawn while loading saved scope", 409)
	}
	return v, nil
}
