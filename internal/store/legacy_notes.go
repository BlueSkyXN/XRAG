package store

import (
	"context"

	"github.com/BlueSkyXN/XRAG/core"
	db "github.com/BlueSkyXN/XRAG/internal/sqlite"
)

type legacyNote struct {
	key        string
	projection core.Document // 只保留标题、属性和笔记元数据
	bytes      int
}

// PopulateNotes 只处理已按权限和查询范围筛选的旧投影。即使命中缓存，也要在同一读事务
// 核对固定的文件版仍可用。新投影直接返回，不读取数据库。
func (s *Store) PopulateNotes(ctx context.Context, docs []core.Document) error {
	index := map[string]int{}
	keys := map[string]string{}
	gone := core.Err("REF_GONE", "saved note edition unavailable or changed", 410)
	for i, d := range docs {
		if d.Note != nil || !core.IsNotePath(d.Path) {
			continue
		}
		key := core.Hash([]any{d.KB, d.Path, d.FileHash, d.Title, d.Fields})
		if old, ok := keys[d.Edition]; ok && old != key {
			return gone
		}
		index[d.Edition], keys[d.Edition] = i, key
	}
	if len(index) == 0 {
		return nil
	}
	result := make(map[string]legacyNote, len(index))
	err := s.DB.Tx(ctx, false, func(c *db.Conn) error {
		// 用一次参数化查询校验全部目标。缓存命中时 SQLite 无需解析包含正文、块和向量的 JSON。
		missing := make(map[string]bool, len(index))
		for id, key := range keys {
			missing[id] = s.legacyNotes[id].key != key
		}
		const query = `SELECT e.id,e.kb,e.path,e.hash,
			CASE WHEN wanted.value THEN json_extract(e.data,'$.body') END body
			FROM json_each(?) wanted JOIN edition e ON e.id=wanted.key
			JOIN file f ON f.kb=e.kb AND f.path=e.path
			WHERE f.withdrawn=0 AND (e.state='retired' OR (e.state='active' AND f.active=e.id))
			AND NOT EXISTS(SELECT 1 FROM kb_options o WHERE o.kb=e.kb AND o.deleted=1)`
		bytes := 0
		err := c.Each(query, []any{core.JSON(missing)}, func(row db.Row) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			id := db.String(row, "id")
			d := docs[index[id]]
			if d.KB != db.String(row, "kb") || d.Path != db.String(row, "path") || d.FileHash != db.String(row, "hash") {
				return gone
			}
			item := s.legacyNotes[id]
			if missing[id] {
				body, ok := row["body"].(string)
				if !ok || core.TextHash(body) != d.FileHash {
					return gone
				}
				p := cloneCompactDocument(core.Document{Fields: d.Fields, Title: d.Title})
				p.Body = body
				core.ProjectLegacyNote(&p)
				p.Body = ""
				item = legacyNote{key: keys[id], projection: p, bytes: len(core.JSON(p)) + len(id) + len(keys[id])}
			}
			result[id] = item
			bytes += item.bytes
			return nil
		})
		if err != nil {
			return err
		}
		if len(result) != len(index) {
			return gone
		}
		s.legacyNotes = nil
		if bytes <= maxCompactBytes && len(result) <= maxCompactDocs {
			s.legacyNotes = result
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i := range docs {
		d := &docs[i]
		if item, ok := result[d.Edition]; ok && d.Note == nil && core.IsNotePath(d.Path) {
			p := cloneCompactDocument(item.projection)
			d.Title, d.Fields, d.Note = p.Title, p.Fields, p.Note
		}
	}
	return nil
}
