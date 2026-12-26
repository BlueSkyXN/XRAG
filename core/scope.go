package core

// SavedScope 描述当前响应签发的 handle。Total 仍指裁剪前的度量。
type SavedScope struct {
	Members int    `json:"members"`
	Unit    string `json:"unit"`
	Basis   string `json:"basis"`
	Reason  string `json:"reason,omitempty"`
}

func describeSavedScope(h scopeData, trimmed bool) *SavedScope {
	info := &SavedScope{Members: scopeMembers(h), Unit: scopeUnit(h), Basis: h.Basis}
	if trimmed {
		info.Reason = "per_file"
	}
	return info
}

// scopeClassification separates the scope basis of the current query's metric
// from the scope basis inherited by a saved downstream handle.
type scopeClassification struct {
	MetricBasis string
	HandleBasis string
	Trimmed     bool
}

// classifyScope is shared by indexed and general query execution paths.
// Raw matching and exact totals are determined before member selection; only
// actual member removal (such as per_file dropping matches) or non-exhaustive
// candidate retrieval downgrades the downstream handle to "candidate".
func classifyScope(action, upstreamBasis string, complete, approximate, trimmed bool) scopeClassification {
	metricBasis := upstreamBasis
	if metricBasis == "" {
		metricBasis = "corpus"
	}
	handleBasis := metricBasis
	if trimmed || !complete || approximate || action == "+ask" || action == "search.semantic" || action == "search.external" {
		handleBasis = "candidate"
	}
	return scopeClassification{
		MetricBasis: metricBasis,
		HandleBasis: handleBasis,
		Trimmed:     trimmed,
	}
}

func docIdentityKey(d Document) string {
	return d.KB + "\x00" + d.Path + "\x00" + d.Edition + "\x00" + d.FileHash
}

func refFileIdentityKey(r Ref) string {
	return r.KB + "\x00" + r.Path + "\x00" + r.Edition + "\x00" + r.FileHash
}

// scopeIsWholeFiles reports whether h carries explicit, verifiable proof that
// every member covers a complete file edition rather than a partial chunk subset.
// Legacy or ambiguous handles without complete-scope proof return false so
// restoration never widens a restricted chunk scope via file path.
func scopeIsWholeFiles(h scopeData) bool {
	if !h.Files {
		return false
	}
	if len(h.Refs) > 0 {
		for _, r := range h.Refs {
			if r.ChunkID != "" || r.RangeStart != nil || r.RangeEnd != nil {
				return false
			}
		}
		return true
	}
	if len(h.View.Documents) == 0 {
		return false
	}
	allowed := make(map[string]bool, len(h.IDs))
	for _, id := range h.IDs {
		allowed[id] = true
	}
	for _, d := range h.View.Documents {
		// files.tree 也可以选中空文件或只有 front matter 的文件。
		// 只有上面显式标记为整文件的句柄才能通过此处。
		for _, ch := range d.Chunks {
			if !allowed[ch.ID] {
				return false
			}
		}
	}
	return true
}

func scopeMembers(h scopeData) int {
	if scopeIsWholeFiles(h) {
		if len(h.Refs) > 0 {
			seen := make(map[string]bool, len(h.Refs))
			for _, r := range h.Refs {
				seen[refFileIdentityKey(r)] = true
			}
			return len(seen)
		}
		seen := make(map[string]bool, len(h.View.Documents))
		for _, d := range h.View.Documents {
			seen[docIdentityKey(d)] = true
		}
		return len(seen)
	}
	return len(Unique(h.IDs))
}

func scopeUnit(h scopeData) string {
	if scopeIsWholeFiles(h) {
		return "files"
	}
	return "chunks"
}

// filterViewDocs keeps whole Documents (with all of their original Chunks intact)
// matching the given file identity keys. Preserving each document's complete
// chunk list is required so downstream allowedSpans and whole-file checks can
// distinguish a complete file from a partial chunk projection.
func filterViewDocs(v View, keys map[string]bool) View {
	out := v
	out.Documents = nil
	for _, d := range v.Documents {
		if keys[docIdentityKey(d)] {
			out.Documents = append(out.Documents, d)
		}
	}
	return out
}

// 块句柄只依赖包含入选块的文件版。保留这些文件的原始块边界，
// 续查仍用 IDs 限定范围。读取旧版整库快照时也采用同一规则。
func chunkScopeView(v View, ids []string) View {
	selected := make(map[string]bool, len(ids))
	for _, id := range ids {
		selected[id] = true
	}
	out := v
	out.Documents = nil
	for _, d := range v.Documents {
		for _, c := range d.Chunks {
			if selected[c.ID] {
				out.Documents = append(out.Documents, d)
				break
			}
		}
	}
	return out
}
