package adapters

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BlueSkyXN/XRAG/core"
)

// 每个 Local 实例只保留最近一次成功扫描。并发查询可继续使用旧视图，
// 目录变化和取消都不会让一次未完成的扫描覆盖它。
type localIndex struct {
	root, origin, kb string
	started          time.Time
	files            map[string]*localFile
	words            map[string]*localWords
}

type localFile struct {
	info fs.FileInfo
	doc  core.Document
}

type localWords struct {
	once   sync.Once
	title  string
	text   string
	counts map[string]int
	length int
}

var markupWord = regexp.MustCompile(`[a-zA-Z0-9_][a-zA-Z0-9_.-]*`)

// Local 两侧都忽略词尾的点和连接符，保留标识符内部的连接符。
// core.Terms 的文档词元还用于持久化稀疏向量，不能在这里改动其格式。
func localTerms(text string, query bool) []string {
	terms := core.Terms(text, query)
	checkMarkup := false
	for i, term := range terms {
		terms[i] = strings.TrimRight(term, ".-")
		checkMarkup = checkMarkup || strings.HasSuffix(terms[i], "_")
	}
	if !query && checkMarkup {
		// 保留原词，同时让 _API_KEY_ 和 __API_KEY__ 可按强调内容命中。
		for _, word := range markupWord.FindAllString(text, -1) {
			word = strings.TrimRight(word, ".-")
			body := strings.Trim(word, "_")
			n := len(word) - len(strings.TrimLeft(word, "_"))
			if (n == 1 || n == 2) && len(body) > 0 && len(word)-len(body) == 2*n {
				terms = append(terms, strings.ToLower(body))
			}
		}
	}
	return terms
}

func (idx *localIndex) frequencies(c core.Chunk) *localWords {
	var w *localWords
	if idx != nil {
		w = idx.words[c.ID]
	}
	// 调用者可能提供自己的视图，不能用同 ID 的不同正文填充共享词频表。
	if w == nil || w.title != c.Title || w.text != c.Text {
		w = &localWords{}
	}
	w.once.Do(func() {
		tokens := localTerms(c.Title+" "+c.Text, false)
		w.length = len(tokens)
		w.counts = make(map[string]int)
		for _, token := range tokens {
			w.counts[token]++
		}
	})
	return w
}

type localInput struct {
	path, rel string
	file      *localFile
	err       error
}

func (l *Local) usableIndex(old *localIndex) *localIndex {
	if old == nil || old.root != l.Root || old.origin != l.Origin || old.kb != l.KB {
		return &localIndex{}
	}
	return old
}

// 全库检索和按引用读取共享目录边界、文件类型和容量检查。此处只收集元数据。
func (l *Local) listFiles(ctx context.Context, old *localIndex) ([]localInput, []int, error) {
	var files []localInput
	var pending []int
	var total int64
	err := filepath.WalkDir(l.Root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			if p != l.Root && (strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(p))
		if !d.Type().IsRegular() || (ext != ".md" && ext != ".markdown" && ext != ".txt") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		total += info.Size()
		if len(files) >= 20000 || info.Size() > 5<<20 || total > 50<<20 {
			return core.Err("SOURCE_LIMIT", "local scan exceeds 20000 files, 5 MiB per file, or 50 MiB total", 422)
		}
		rel, err := filepath.Rel(l.Root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		file := old.files[rel]
		if file == nil || !canReuseLocalFile(file.info, info, old.started) {
			pending = append(pending, len(files))
			file = &localFile{info: info}
		}
		files = append(files, localInput{path: p, rel: rel, file: file})
		return nil
	})
	return files, pending, err
}

func (l *Local) Snapshot(ctx context.Context, kbs []string) (core.View, error) {
	v := core.View{Origin: l.Origin, Mode: "local", At: time.Now(), Documents: []core.Document{}}
	if !core.Subset(kbs, []string{l.KB}) {
		return v, core.Err("PERMISSION_DENIED", "local profile has a different KB namespace", 403)
	}
	prev := l.index.Load()
	old := l.usableIndex(prev)
	files, pending, err := l.listFiles(ctx, old)
	if err != nil {
		return v, err
	}

	// 并行读取新文件和变化的文件。按遍历顺序收集结果和错误，保持排序稳定。
	workers := min(4, len(pending))
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := i; j < len(pending) && ctx.Err() == nil; j += workers {
				f := &files[pending[j]]
				f.file.doc, f.err = l.loadFile(f.path, f.rel, f.file.info, old.files[f.rel])
				if f.err != nil {
					return
				}
			}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return v, err
	}
	v.Documents = make([]core.Document, 0, len(files))
	if prev == old && len(pending) == 0 && len(files) == len(old.files) {
		for _, f := range files {
			v.Documents = append(v.Documents, localDocumentCopy(f.file.doc))
		}
		return v, ctx.Err()
	}
	next := &localIndex{
		root: l.Root, origin: l.Origin, kb: l.KB, started: v.At,
		files: make(map[string]*localFile, len(files)), words: make(map[string]*localWords, len(files)),
	}
	// 限定常驻词频表的输入规模。超过预算的块仍正常参与检索，按需分词。
	wordBudget := 8 << 20
	for _, f := range files {
		if f.err != nil {
			return core.View{}, f.err
		}
		next.files[f.rel] = f.file
		doc := f.file.doc
		for _, c := range doc.Chunks {
			n := len(c.Title) + len(c.Text)
			if n <= wordBudget {
				w := old.words[c.ID]
				if w == nil {
					w = &localWords{title: c.Title, text: c.Text}
				}
				next.words[c.ID] = w
				wordBudget -= n
			}
		}
		v.Documents = append(v.Documents, localDocumentCopy(doc))
	}
	if err := ctx.Err(); err != nil {
		return core.View{}, err
	}
	l.index.CompareAndSwap(prev, next)
	return v, nil
}

// 一次续查或批量回读共用一份目录清单。只有实际引用的文件才加载正文，
// 局部读取也不会替换全库索引。按路径查找时只使用遍历得到的文件。
func (l *Local) batchDocuments() func(context.Context, string) (core.Document, error) {
	var old *localIndex
	var byPath map[string]*localInput
	return func(ctx context.Context, path string) (core.Document, error) {
		if err := ctx.Err(); err != nil {
			return core.Document{}, err
		}
		if byPath == nil {
			old = l.usableIndex(l.index.Load())
			files, _, err := l.listFiles(ctx, old)
			if err != nil {
				return core.Document{}, err
			}
			byPath = make(map[string]*localInput, len(files))
			for i := range files {
				byPath[files[i].rel] = &files[i]
			}
		}
		f := byPath[path]
		if f == nil {
			return core.Document{}, core.Err("REF_GONE", "local file no longer exists", 410)
		}
		// 已发布的 localFile 总有版本号。只有本批新建的记录需要加载。
		if f.file.doc.Edition == "" && f.err == nil {
			f.file.doc, f.err = l.loadFile(f.path, f.rel, f.file.info, old.files[path])
		}
		return f.file.doc, f.err
	}
}

// 返回给调用者的切片和可变字段不能影响后续查询。
func localDocumentCopy(d core.Document) core.Document {
	d.Fields = cloneLocalValue(d.Fields).(map[string]any)
	d.Chunks = slices.Clone(d.Chunks)
	for i := range d.Chunks {
		d.Chunks[i].Fields = d.Fields
		d.Chunks[i].Heading = slices.Clone(d.Chunks[i].Heading)
	}
	return d
}

func cloneLocalValue(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = cloneLocalValue(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = cloneLocalValue(item)
		}
		return out
	}
	return value
}

func sameLocalFile(a, b fs.FileInfo) bool {
	return a.Mode() == b.Mode() && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime()) &&
		os.SameFile(a, b) && localChangeTime(a).Equal(localChangeTime(b))
}

func canReuseLocalFile(a, b fs.FileInfo, scanned time.Time) bool {
	// 没有可靠的变更时间、时间粒度过粗或刚刚写入时，重新校验正文。
	// 单独使用大小和 mtime 会漏掉等长改写后恢复原时间的文件。
	changed := localChangeTime(b)
	return changed.Nanosecond() != 0 && changed.Add(time.Second).Before(scanned) && sameLocalFile(a, b)
}

func (l *Local) loadFile(path, rel string, before fs.FileInfo, old *localFile) (core.Document, error) {
	f, err := os.Open(path)
	if err != nil {
		return core.Document{}, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !sameLocalFile(before, opened) {
		return core.Document{}, core.Err("SOURCE_CHANGED", "local file changed before opening", 409)
	}
	b, err := io.ReadAll(io.LimitReader(f, before.Size()+1))
	if err != nil {
		return core.Document{}, err
	}
	after, err := os.Lstat(path)
	if err != nil || int64(len(b)) != before.Size() || !sameLocalFile(before, after) {
		return core.Document{}, core.Err("SOURCE_CHANGED", "local file changed during scan", 409)
	}
	body, err := core.Normalize(b)
	if err != nil {
		return core.Document{}, err
	}
	if old != nil && old.doc.Body == body {
		return old.doc, nil
	}
	edition := "local_" + core.Hash([]string{l.Origin, rel, body})[:32]
	return core.Parse(l.KB, rel, body, edition, "local")
}
