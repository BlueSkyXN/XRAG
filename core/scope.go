package core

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
