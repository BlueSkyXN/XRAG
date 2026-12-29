package adapters

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/BlueSkyXN/XRAG/core"
)

var weKnoraKeyRef = regexp.MustCompile(`^(env:[A-Za-z_][A-Za-z0-9_]*|file:[^\s\x00][^\r\n\x00]*)$`)

func (p ExternalConfig) validateProtocol() error {
	switch p.Kind {
	case "", "graphrag":
		if p.AuthHeader != "" {
			return core.Err("INVALID_ARGUMENT", "auth_header only applies to WeKnora", 400)
		}
		if p.Kind == "graphrag" && (len(p.Kbs) != 1 || !core.ValidKB(p.Kbs[0])) {
			return core.Err("INVALID_ARGUMENT", "GraphRAG requires exactly one upstream knowledge base ID", 400)
		}
	case "weknora":
		if len(p.Kbs) != 1 || !core.ValidKB(p.Kbs[0]) {
			return core.Err("INVALID_ARGUMENT", "WeKnora requires exactly one upstream knowledge base ID", 400)
		}
		if !weKnoraKeyRef.MatchString(p.Key) || (p.AuthHeader != "" && p.AuthHeader != "X-API-Key" && p.AuthHeader != "Authorization") {
			return core.Err("INVALID_ARGUMENT", "WeKnora requires an env/file key reference and X-API-Key or Authorization", 400)
		}
	default:
		return core.Err("INVALID_ARGUMENT", "unknown external provider kind", 400)
	}
	return nil
}

type weKnoraClient struct {
	base, kb string
	headers  map[string]string
}

func (p ExternalConfig) weKnoraClient() (weKnoraClient, error) {
	key, err := Secret(p.Key)
	if err != nil {
		return weKnoraClient{}, err
	}
	headers := map[string]string{"X-API-Key": key}
	if p.AuthHeader == "Authorization" {
		headers = map[string]string{"Authorization": "Bearer " + key}
	}
	return weKnoraClient{strings.TrimRight(p.URL, "/") + "/api/v1", p.Kbs[0], headers}, nil
}

// 原生 API 在零命中时可能返回 data:null。缺失 data、部分响应和失败响应不能作为零命中。
func (c weKnoraClient) call(ctx context.Context, path string, body, out any) error {
	method := http.MethodGet
	if body != nil {
		method = http.MethodPost
	}
	var result struct {
		Success    bool            `json:"success"`
		Data       json.RawMessage `json:"data"`
		Partial    bool            `json:"partial"`
		Page       *int            `json:"page"`
		Coverage   core.Coverage   `json:"coverage"`
		HasMore    bool            `json:"has_more"`
		NextCursor string          `json:"next_cursor"`
	}
	err := callWithErrorDecoder(ctx, method, c.base+path, c.headers, body, &result, func(status int, _ []byte) error {
		switch {
		case status == 401 || status == 403:
			return core.Err("PERMISSION_DENIED", "WeKnora refused access to the requested resource", 403)
		case method == http.MethodGet && (status == 404 || status == 410):
			return core.Err("REF_GONE", "WeKnora evidence is no longer available", 410)
		case status >= 200 && status < 300:
			return core.Err("INCOMPLETE_RESULT", "WeKnora did not return a complete response", 422)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if result.Partial || result.Coverage.ExecutionPartial || result.Page != nil || result.HasMore || result.NextCursor != "" {
		return core.Err("INCOMPLETE_RESULT", "WeKnora returned a partial or paginated response", 422)
	}
	if !result.Success || json.Unmarshal(result.Data, out) != nil {
		return core.Err("BACKEND_UNAVAILABLE", "invalid WeKnora response", 503)
	}
	return nil
}

type weKnoraDocument struct {
	ID      string `json:"id"`
	KB      string `json:"knowledge_base_id"`
	Status  string `json:"parse_status"`
	Enabled string `json:"enable_status"`
	Updated string `json:"updated_at"`
}

func (c weKnoraClient) document(ctx context.Context, id string) (weKnoraDocument, error) {
	var doc weKnoraDocument
	if err := c.call(ctx, "/knowledge/"+id, nil, &doc); err != nil {
		return doc, err
	}
	if doc.ID != id || doc.KB != c.kb || doc.Updated == "" {
		return doc, core.Err("REF_ORIGIN_MISMATCH", "cannot verify WeKnora document identity", 409)
	}
	if doc.Enabled == "disabled" || doc.Status == "deleting" || doc.Status == "cancelled" {
		return doc, core.Err("REF_WITHDRAWN", "WeKnora document was withdrawn", 410)
	}
	if doc.Status != "completed" || doc.Enabled != "enabled" {
		return doc, core.Err("INCOMPLETE_RESULT", "WeKnora document is not ready", 422)
	}
	return doc, nil
}

type weKnoraChunk struct {
	ID          string `json:"id"`
	KB          string `json:"knowledge_base_id"`
	Doc         string `json:"knowledge_id"`
	Type        string `json:"chunk_type"`
	Content     string `json:"content"`
	Revision    *int   `json:"content_revision"`
	Enabled     *bool  `json:"is_enabled"`
	IndexStatus string `json:"index_status"`
}

func (c weKnoraClient) chunk(ctx context.Context, doc, id string) (weKnoraChunk, error) {
	var ch weKnoraChunk
	if err := c.call(ctx, "/chunks/by-id/"+id, nil, &ch); err != nil {
		return ch, err
	}
	if ch.ID != id || ch.Doc != doc || ch.KB != c.kb {
		return ch, core.Err("REF_ORIGIN_MISMATCH", "WeKnora chunk belongs to a different origin", 409)
	}
	if ch.Enabled != nil && !*ch.Enabled {
		return ch, core.Err("REF_WITHDRAWN", "WeKnora chunk was disabled", 410)
	}
	if ch.Enabled == nil || ch.Revision == nil || *ch.Revision < 0 || ch.Type == "" || strings.TrimSpace(ch.Content) == "" || (ch.IndexStatus != "" && ch.IndexStatus != "ready") {
		return ch, core.Err("INCOMPLETE_RESULT", "cannot verify WeKnora chunk content or revision", 422)
	}
	return ch, nil
}

// 只在上游引用中保存定位和版本信息。回读路径始终由当前授权配置构造。
type weKnoraPin struct {
	Doc      string `json:"knowledge_id"`
	Chunk    string `json:"chunk_id"`
	Updated  string `json:"knowledge_updated_at"`
	Type     string `json:"chunk_type"`
	Revision int    `json:"content_revision"`
	Hash     string `json:"content_sha256"`
}

func (ch weKnoraChunk) pin(doc weKnoraDocument) weKnoraPin {
	return weKnoraPin{doc.ID, ch.ID, doc.Updated, ch.Type, *ch.Revision, core.TextHash(ch.Content)}
}

func (pin weKnoraPin) fields(kb string) map[string]any {
	return map[string]any{
		"knowledge_base_id": kb, "knowledge_id": pin.Doc, "chunk_id": pin.Chunk,
		"knowledge_updated_at": pin.Updated, "chunk_type": pin.Type,
		"content_revision": pin.Revision, "content_sha256": pin.Hash,
	}
}

func (p ExternalConfig) searchWeKnora(ctx context.Context, q core.Request) ([]core.Item, error) {
	// 同一轮的搜索、文档和分块检查共用超时，避免随命中数线性延长。
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	client, err := p.weKnoraClient()
	if err != nil {
		return nil, err
	}
	limit := q.Limit
	if limit == 0 {
		limit = core.DefaultLimit
	}
	if limit < 1 || limit > core.MaxLimit || strings.TrimSpace(q.Q) == "" {
		return nil, core.Err("INVALID_ARGUMENT", "provide a query and a limit in 1..100", 400)
	}
	var hits []struct {
		weKnoraChunk
		Title string  `json:"knowledge_title"`
		Score float64 `json:"score"`
	}
	body := map[string]any{"query_text": q.Q, "match_count": limit, "skip_context_enrichment": true}
	if err = client.call(ctx, "/knowledge-bases/"+client.kb+"/hybrid-search", body, &hits); err != nil {
		return nil, err
	}
	if len(hits) > limit {
		return nil, core.Err("INCOMPLETE_RESULT", "WeKnora returned more chunks than requested", 422)
	}
	seen := make(map[string]bool)
	for _, hit := range hits {
		if hit.KB != client.kb || !core.ValidKB(hit.ID) || !core.ValidKB(hit.Doc) || seen[hit.ID] {
			return nil, core.Err("INCOMPLETE_RESULT", "invalid, duplicate or cross-KB WeKnora search hit", 422)
		}
		seen[hit.ID] = true
	}
	docs := make(map[string]weKnoraDocument)
	items := make([]core.Item, 0, len(hits))
	for _, hit := range hits {
		doc, ok := docs[hit.Doc]
		if !ok {
			doc, err = client.document(ctx, hit.Doc)
			if err != nil {
				return nil, err
			}
			docs[hit.Doc] = doc
		}
		// v0.9.1 的搜索结果不序列化 content_revision，必须到分块详情核对。
		ch, err := client.chunk(ctx, hit.Doc, hit.ID)
		if err != nil {
			return nil, err
		}
		if hit.Content != ch.Content || hit.Type != ch.Type || (hit.Revision != nil && *hit.Revision != *ch.Revision) {
			return nil, core.Err("SOURCE_CHANGED", "WeKnora chunk changed during search", 409)
		}
		pin := ch.pin(doc)
		items = append(items, core.Item{
			Kind: "external", KB: client.kb, Path: "weknora/" + p.ID + "/" + hit.Doc,
			Title: hit.Title, Text: ch.Content, Score: hit.Score, Ranking: "upstream_rank",
			Fields:   pin.fields(client.kb),
			External: &core.ExternalReference{Provider: p.ID, Kind: p.Kind, Origin: p.URL, Revision: p.Revision(), UpstreamRef: core.JSON(pin)},
		})
	}
	return items, nil
}

func (p ExternalConfig) readWeKnora(ctx context.Context, ref core.ExternalReference, q core.Request) (core.Response, error) {
	var res core.Response
	if q.ContextLines != 0 {
		return res, core.Err("CAPABILITY_UNAVAILABLE", "WeKnora chunk reads do not provide document line context", 422)
	}
	var pin weKnoraPin
	if json.Unmarshal([]byte(ref.UpstreamRef), &pin) != nil || !core.ValidKB(pin.Doc) || !core.ValidKB(pin.Chunk) || ref.Origin != p.URL {
		return res, core.Err("REF_ORIGIN_MISMATCH", "invalid WeKnora reference", 409)
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	client, err := p.weKnoraClient()
	if err != nil {
		return res, err
	}
	doc, err := client.document(ctx, pin.Doc)
	if err != nil {
		return res, err
	}
	ch, err := client.chunk(ctx, pin.Doc, pin.Chunk)
	if err != nil {
		return res, err
	}
	if ch.pin(doc) != pin {
		return res, core.Err("REF_GONE", "WeKnora evidence changed; repeat the search", 410)
	}
	text := []rune(ch.Content)
	if q.Offset < 0 || q.Offset > len(text) || q.Length < 0 {
		return res, core.Err("INVALID_ARGUMENT", "invalid WeKnora read range", 400)
	}
	if q.Length == 0 {
		q.Length = core.DefaultMaxChars
	}
	end := q.Offset + min(len(text)-q.Offset, q.Length)
	data := map[string]any{
		"kind": "chunk", "kb": client.kb, "path": "weknora/" + p.ID + "/" + pin.Doc,
		"fields": pin.fields(client.kb), "availability": "available", "freshness": "current",
		"text": string(text[q.Offset:end]), "offset": q.Offset, "length": end - q.Offset, "total_chars": len(text),
	}
	if end < len(text) {
		data["next_offset"] = end
		res.Coverage.DisplayTruncated = true
	}
	res.Data = data
	return res, nil
}
