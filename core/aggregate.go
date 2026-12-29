package core

import (
	"cmp"
	"math"
	"sort"
	"strings"
	"time"
)

func validDataField(field string) bool {
	return field == "kb" || field == "path" || field == "title" ||
		(strings.HasPrefix(field, "fields.") && strings.TrimSpace(field[7:]) != "")
}

func validateAggregate(q Request) error {
	if len(q.GroupBy) > 3 {
		return Err("INVALID_ARGUMENT", "group_by accepts up to three fields", 400)
	}
	seen := map[string]bool{}
	for _, name := range q.GroupBy {
		if !validDataField(name) || seen[name] {
			return Err("INVALID_ARGUMENT", "group_by needs unique fields from kb, path, title or fields.<name>", 400)
		}
		seen[name] = true
	}
	if q.DistinctBy != "" && !validDataField(q.DistinctBy) {
		return Err("INVALID_ARGUMENT", "distinct_by must be kb, path, title or fields.<name>", 400)
	}
	return nil
}

// JSON 的数字与数字字符串不混用。日期只比较有效的日历日，避免把版本号或编号当成日期。
func rangeNumber(v any) (float64, bool) {
	var n float64
	switch x := v.(type) {
	case int:
		n = float64(x)
	case int64:
		n = float64(x)
	case float64:
		n = x
	default:
		return 0, false
	}
	return n, !math.IsNaN(n) && math.Abs(n) < 1<<53
}

func calendarDate(v any) (string, bool) {
	s, ok := v.(string)
	if !ok || len(s) != len(time.DateOnly) {
		return "", false
	}
	_, err := time.Parse(time.DateOnly, s)
	return s, err == nil
}

func rangeFilter(actual any, f Filter) (bool, error) {
	invalid := func() (bool, error) {
		return false, Err("FILTER_UNSUPPORTED", "gt/gte/lt/lte require fields.<name> and a JSON number (absolute value below 2^53) or a YYYY-MM-DD date", 422)
	}
	if !strings.HasPrefix(f.Field, "fields.") || !validDataField(f.Field) {
		return invalid()
	}
	var order int
	if n, ok := rangeNumber(f.Value); ok {
		a, numeric := rangeNumber(actual)
		if !numeric {
			return false, nil
		}
		order = cmp.Compare(a, n)
	} else if d, ok := calendarDate(f.Value); ok {
		a, date := calendarDate(actual)
		if !date {
			return false, nil
		}
		order = strings.Compare(a, d)
	} else {
		return invalid()
	}
	switch f.Op {
	case "gt":
		return order > 0, nil
	case "gte":
		return order >= 0, nil
	case "lt":
		return order < 0, nil
	case "lte":
		return order <= 0, nil
	}
	return invalid()
}

func groupField(d Document, name string) (any, error) {
	var value any
	switch name {
	case "kb":
		value = d.KB
	case "path":
		value = d.Path
	case "title":
		value = d.Title
	default:
		value = d.Fields[strings.TrimPrefix(name, "fields.")]
	}
	switch x := value.(type) {
	case string:
		if strings.TrimSpace(x) != "" {
			return x, nil
		}
	case bool:
		return x, nil
	default:
		if n, ok := rangeNumber(value); ok {
			if n == 0 {
				n = 0 // 归一化 JSON -0。
			}
			return n, nil
		}
	}
	return nil, Err("FILTER_UNSUPPORTED", name+" must be a nonempty scalar in every matching file; narrow the scope or choose another field", 422)
}

func orderedFiles(files map[string]*fileGroup) []string {
	keys := make([]string, 0, len(files))
	for key, fg := range files {
		if fg.totalChunks == 0 || len(fg.chunkIDs) > 0 {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

func aggregateFiles(q Request, origin string, files map[string]*fileGroup, chunks map[string]Chunk, whole bool) ([]Item, map[string]any, map[string]int, error) {
	type bucket struct {
		values map[string]any
		ids    map[string]bool
		files  int
		refs   []string
	}
	groups := map[string]*bucket{}
	distinct := map[string]bool{}
	byKB := map[string]int{}
	keys := orderedFiles(files)
	for _, key := range keys {
		fg := files[key]
		d := fg.doc
		byKB[d.KB]++
		values := make(map[string]any, len(q.GroupBy))
		for _, field := range q.GroupBy {
			v, err := groupField(d, field)
			if err != nil {
				return nil, nil, nil, err
			}
			values[field] = v
		}
		gk := JSON(values)
		b := groups[gk]
		if b == nil {
			b = &bucket{values: values}
			if q.DistinctBy != "" {
				b.ids = make(map[string]bool)
			}
			groups[gk] = b
		}
		b.files++
		if q.DistinctBy != "" {
			v, err := groupField(d, q.DistinctBy)
			if err != nil {
				return nil, nil, nil, err
			}
			id := JSON(v)
			b.ids[id], distinct[id] = true, true
		}
		if len(b.refs) < 3 {
			ref := documentRef(origin, d)
			if !whole || len(fg.chunkIDs) < fg.totalChunks {
				ref = chunkRef(origin, chunks[fg.chunkIDs[0]])
			}
			b.refs = append(b.refs, EncodeRef(ref))
		}
	}
	// 全局唯一数按原始字段值计算。同一 ID 跨组出现时，分组计数不可相加。
	data := map[string]any{"matched_files": len(keys), "group_by": append([]string{}, q.GroupBy...)}
	if q.DistinctBy != "" {
		data["distinct_by"], data["distinct_count"] = q.DistinctBy, len(distinct)
	}
	count := func(b *bucket) int {
		if q.DistinctBy != "" {
			return len(b.ids)
		}
		return b.files
	}
	order := make([]string, 0, len(groups))
	for key := range groups {
		order = append(order, key)
	}
	sort.Slice(order, func(i, j int) bool {
		a, b := count(groups[order[i]]), count(groups[order[j]])
		if a != b {
			return a > b
		}
		return order[i] < order[j]
	})
	items := make([]Item, 0, len(groups))
	for _, key := range order {
		b := groups[key]
		items = append(items, Item{Kind: "group", Fields: map[string]any{
			"group": b.values, "count": count(b), "files": b.files,
		}, Refs: b.refs})
	}
	return items, data, byKB, nil
}
