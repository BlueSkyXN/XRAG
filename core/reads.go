package core

import (
	"context"
	"maps"
	"slices"
	"unicode/utf8"
)

// 外部引用由本机的结果缓存签发。上游负责按固定版本截取正文，
// 返回给调用方的 ref 仍须能在原来的本机连接上续读。
func (e *Engine) readPeer(ctx context.Context, ref ExternalReference, q Request, coverage *Coverage) (any, error) {
	var res Response
	var err error
	if reader, ok := e.External.(interface {
		ReadExternalRange(context.Context, ExternalReference, Request) (Response, error)
	}); ok {
		res, err = reader.ReadExternalRange(ctx, ref, q)
	} else if q.Offset != 0 || q.Length != 0 || q.ContextLines != 0 {
		return nil, Err("CAPABILITY_UNAVAILABLE", "this external reader does not support ranges or line context", 422)
	} else {
		res.Data, err = e.External.ReadExternal(ctx, ref)
	}
	if err != nil {
		return nil, err
	}
	coverage.Consistency = "upstream_live"
	coverage.ExecutionPartial = res.Coverage.ExecutionPartial
	coverage.DisplayTruncated = res.Coverage.DisplayTruncated
	if data, ok := res.Data.(map[string]any); ok && data != nil {
		data = maps.Clone(data)
		data["ref"] = q.Ref
		coverage.DisplayTruncated = coverage.DisplayTruncated || data["next_offset"] != nil || data["content_truncated"] == true
		return data, nil
	}
	return res.Data, nil
}

const MaxBatchRefs = 32

// ReferenceReader 复用仓库的单条原文读取语义。可选的 BatchReader 仅在本次请求内使用。
type ReferenceReader func(context.Context, Ref) (Document, *Chunk, string, error)

type SourceRead struct {
	Index          int       `json:"index"`
	Status         string    `json:"status"`
	Data           *ReadData `json:"data,omitempty"`
	Error          *Error    `json:"error,omitempty"`
	ContextOmitted bool      `json:"context_omitted,omitempty"`
}

type ReadBatch struct {
	Reads     []SourceRead `json:"reads"`
	CharsUsed int          `json:"chars_used"`
	Omitted   int          `json:"omitted,omitempty"`
}

func (e *Engine) readBatch(ctx context.Context, q Request, resp Response) (Response, error) {
	epoch, err := e.Repo.Epoch(ctx)
	if err != nil {
		return Response{}, err
	}
	resp.Total = Count(len(q.Refs), "references", "enumerated")
	resp.Coverage = Coverage{Consistency: consistency(e.Mode), ScopeBasis: "enumerated"}
	batch, err := e.readSources(ctx, q, epoch, &resp.Coverage)
	if err != nil {
		return Response{}, err
	}
	resp.Data = batch
	return resp, nil
}

// readSources 只读固定原文引用，不跟随临时结果、聚合或外部服务引用。
// 一批中任意一项失败都保留位置；撤回代次变化时整批作废。
func (e *Engine) readSources(ctx context.Context, q Request, epoch int64, coverage *Coverage) (ReadBatch, error) {
	batch := ReadBatch{Reads: make([]SourceRead, len(q.Refs))}
	read := ReferenceReader(e.Repo.Read)
	if repo, ok := e.Repo.(interface{ BatchReader() ReferenceReader }); ok {
		read = repo.BatchReader()
	}
	perRef := q.Length
	if perRef == 0 {
		perRef = DefaultMaxChars
	}
	for i, raw := range q.Refs {
		if err := ctx.Err(); err != nil {
			return ReadBatch{}, err
		}
		entry := &batch.Reads[i]
		entry.Index = i
		remaining := q.MaxChars - batch.CharsUsed
		if remaining <= 0 {
			entry.Status = "budget_exhausted"
			coverage.DisplayTruncated = true
			coverage.ExecutionPartial = true
			continue
		}
		ref, err := DecodeRef(raw)
		if err == nil && ref.ResultID != "" {
			err = Err("INVALID_ARGUMENT", "use a source ref or support_refs for batch reads; read result refs individually", 400)
		}
		var data ReadData
		if err == nil {
			q.Length = min(perRef, remaining)
			data, err = readSource(ctx, read, ref, q)
		}
		if err != nil {
			entry.Status, entry.Error = "error", AsError(err)
			coverage.ExecutionPartial = true
			continue
		}
		batch.CharsUsed += data.Length
		if data.Window != nil {
			// 窗口按完整行返回，预算不够时明确省略，避免伪造引用行号。
			n := utf8.RuneCountInString(data.Window.Text)
			if n > q.MaxChars-batch.CharsUsed {
				data.Window = nil
				entry.ContextOmitted = true
			} else {
				batch.CharsUsed += n
			}
		}
		entry.Status, entry.Data = "ok", &data
		if data.NextOffset != nil || entry.ContextOmitted {
			entry.Status = "truncated"
			coverage.DisplayTruncated = true
		}
	}
	current, err := e.Repo.Epoch(ctx)
	if err != nil {
		return ReadBatch{}, err
	}
	if current != epoch {
		return ReadBatch{}, Err("VIEW_INVALIDATED", "source withdrawn during batch read", 409)
	}
	return batch, nil
}

// resultPage 先按原结果顺序翻页，再按本页实际出现的关系读取证据。
// 支撑块在图遍历时已受 within 和 filters 限制，不额外读取相邻块。
func (e *Engine) resultPage(ctx context.Context, d resultData, offset, limit, maxChars int) (Response, error) {
	var resp Response
	var err error
	if d.Lazy {
		resp, err = e.lazyPage(ctx, d, offset, limit, maxChars)
	} else {
		resp = page(d, offset, limit, maxChars)
	}
	if err != nil || !d.Request.IncludeEvidence {
		return resp, err
	}
	type key struct{ kb, edition, chunk string }
	indices := map[key]int{}
	refs := []string{}
	for _, it := range resp.Items {
		for _, raw := range it.Refs {
			ref, er := DecodeRef(raw)
			if er != nil {
				return Response{}, er
			}
			k := key{ref.KB, ref.Edition, ref.ChunkID}
			if _, seen := indices[k]; !seen {
				indices[k] = len(refs)
				refs = append(refs, raw)
			}
		}
	}
	n := min(len(refs), MaxBatchRefs)
	batch, err := e.readSources(ctx, Request{Kbs: resp.Kbs, Refs: refs[:n], MaxChars: maxChars}, d.ViewEpoch, &resp.Coverage)
	if err != nil {
		return Response{}, err
	}
	batch.Omitted = len(refs) - n
	if batch.Omitted > 0 {
		resp.Coverage.DisplayTruncated = true
		resp.Coverage.ExecutionPartial = true
		resp.Notes = append(resp.Notes, "Only the first 32 distinct sources on this page were read. Use files_read with the remaining support_refs.")
	}
	for i := range resp.Items {
		it := &resp.Items[i]
		it.Edges = slices.Clone(it.Edges)
		for j := range it.Edges {
			edge := &it.Edges[j]
			if index, ok := indices[key{edge.KB, edge.Edition, edge.ChunkID}]; ok && index < n {
				edge.EvidenceIndex = IntPtr(index)
			}
		}
	}
	resp.Data = map[string]any{"evidence": batch}
	return resp, nil
}
