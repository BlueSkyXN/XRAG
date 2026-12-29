package store

import (
	"encoding/json"
	"slices"

	"github.com/BlueSkyXN/XRAG/core"
	db "github.com/BlueSkyXN/XRAG/internal/sqlite"
)

// 每个 Store 最多保留一轮元数据，不缓存 Wiki 正文或向量。
// 预算按投影 JSON 的字节数计算，并单独限制文件和块的数量。
const (
	maxCompactBytes  = 8 << 20
	maxCompactDocs   = 8192
	maxCompactChunks = 16384
)

type compactCache struct {
	epoch int64
	kbs   []string
	docs  map[string]core.Document
}

type compactRead struct {
	prev          map[string]core.Document
	next          map[string]core.Document
	bytes, chunks int
}

// 仍在原事务内按 KB 和当前活动文件版扫描。逐行精确比较整个投影（包括路径、
// 文件版、摘要和分块元数据），同一文件版重建投影也不会复用旧的解析结果。
func (s *Store) loadCachedView(c *db.Conn, plan pushdownPlan, v *core.View, st *QueryStats) error {
	var read compactRead
	if old := s.compactCache; old != nil && old.epoch == v.Epoch && slices.Equal(old.kbs, plan.kbs) {
		read.prev = old.docs
	}
	v.Documents = make([]core.Document, 0, len(read.prev))
	read.next = make(map[string]core.Document, len(read.prev))
	query, args := buildActiveQueryDocSQL(plan, false)
	// 保留原筛选和顺序，只让 SQLite 向 Go 拷贝真正使用的一列。
	query = "SELECT data FROM (" + query + ") ORDER BY kb,path,id"
	if err := scanQueryDocsCached(c, query, args, nil, false, v, st, &read); err != nil {
		return err
	}
	s.compactCache = nil
	if len(read.next) > 0 {
		s.compactCache = &compactCache{epoch: v.Epoch, kbs: slices.Clone(plan.kbs), docs: read.next}
	}
	return nil
}

func (r *compactRead) decode(raw string, st *QueryStats) (core.Document, error) {
	var d core.Document
	if r == nil {
		err := json.Unmarshal([]byte(raw), &d)
		return d, err
	}
	d, ok := r.prev[raw]
	if ok {
		if st != nil {
			st.QueryDocsReused++
		}
	} else if err := json.Unmarshal([]byte(raw), &d); err != nil {
		return d, err
	}
	// 超过预算时仅跳过当前文件。丢掉已缓存的前半部分会让大库每次都走冷查询。
	if r.bytes+len(raw) > maxCompactBytes || r.chunks+len(d.Chunks) > maxCompactChunks || len(r.next) >= maxCompactDocs {
		if !ok {
			return d, nil
		}
	} else {
		r.bytes += len(raw)
		r.chunks += len(d.Chunks)
		r.next[raw] = d
	}
	return cloneCompactDocument(d), nil
}

func cloneCompactField(v any) any {
	switch x := v.(type) {
	case map[string]any:
		if x == nil {
			return x
		}
		out := make(map[string]any, len(x))
		for k, v := range x {
			out[k] = cloneCompactField(v)
		}
		return out
	case []any:
		out := slices.Clone(x)
		for i, v := range x {
			out[i] = cloneCompactField(v)
		}
		return out
	default:
		return v
	}
}

// 每个调用方独立持有所有可变字段，包括笔记、图关系及自定义字段中的嵌套对象。
func cloneCompactDocument(d core.Document) core.Document {
	d.Dictionary = slices.Clone(d.Dictionary)
	d.Fields = cloneCompactField(d.Fields).(map[string]any)
	d.Chunks = slices.Clone(d.Chunks)
	for i := range d.Chunks {
		c := &d.Chunks[i]
		c.Heading = slices.Clone(c.Heading)
		c.MentionNames = slices.Clone(c.MentionNames)
		c.Fields = cloneCompactField(c.Fields).(map[string]any)
		c.Vector = slices.Clone(c.Vector)
	}
	d.Supports = slices.Clone(d.Supports)
	for i, s := range d.Supports {
		if s.EvidenceIndex != nil {
			d.Supports[i].EvidenceIndex = core.IntPtr(*s.EvidenceIndex)
		}
	}
	if d.Note != nil {
		n := *d.Note
		n.Aliases = slices.Clone(n.Aliases)
		n.Tags = slices.Clone(n.Tags)
		n.InlineTags = slices.Clone(n.InlineTags)
		n.Links = slices.Clone(n.Links)
		n.Blocks = slices.Clone(n.Blocks)
		n.Headings = slices.Clone(n.Headings)
		d.Note = &n
	}
	return d
}
