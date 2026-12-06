package searchdb

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/snissn/pequalnp-index/tools/internal/leanparse"
)

const (
	SchemaVersion         = 1
	DeclBlockSize         = 64
	MaxTokensPerDecl      = 36
	MaxTokensPerRichDoc   = 128
	DefaultSearchLimit    = 25
	MaxSearchLimit        = 100
	DefaultRangeBlockSize = 128 * 1024
	DefaultMetaFileName   = "formal-papers-meta.tar.gz"
)

var (
	KeyManifest   = []byte("meta:manifest")
	KeyAtlas      = []byte("meta:atlas")
	KeyMegaAll    = []byte("mega:all")
	KeyCarrierAll = []byte("carrier:all")
)

// FacetCount is a named count entry for area/kind histograms.
type FacetCount struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// RemoteSegmentMeta describes an immutable remote value-log or leaf-log segment
// served via HTTP Range requests in lazy browser mode.
type RemoteSegmentMeta struct {
	Path   string `json:"path"`
	URL    string `json:"url"`
	Size   int64  `json:"size"`
	Blocks int    `json:"blocks"`
	SHA256 string `json:"sha256"`
}

// RepoSummary summarizes a single upstream frontier AI lab repository included
// in the unified multi-repo index.
type RepoSummary struct {
	ID          string `json:"id"`
	Lab         string `json:"lab"`
	Repo        string `json:"repo"`
	Branch      string `json:"branch,omitempty"`
	CommitSHA   string `json:"commit_sha,omitempty"`
	Description string `json:"description,omitempty"`
	Decls       int    `json:"decls"`
	Files       int    `json:"files"`
	Manuscripts int    `json:"manuscripts,omitempty"`
}

// Manifest describes a built TreeDB pack and its indexed corpus statistics.
type Manifest struct {
	SchemaVersion    int                 `json:"schema_version"`
	CommitSHA        string              `json:"commit_sha,omitempty"`
	BuiltAt          string              `json:"built_at"`
	PackFile         string              `json:"pack_file,omitempty"`
	PackBytes        int64               `json:"pack_bytes,omitempty"`
	PackSHA256       string              `json:"pack_sha256,omitempty"`
	MetaFile         string              `json:"meta_file,omitempty"`
	MetaBytes        int64               `json:"meta_bytes,omitempty"`
	MetaSHA256       string              `json:"meta_sha256,omitempty"`
	BlockSize        int                 `json:"block_size,omitempty"`
	RemoteSegments   []RemoteSegmentMeta `json:"remote_segments,omitempty"`
	IndexDBBytes     int64               `json:"index_db_bytes,omitempty"`
	TotalFiles       int                 `json:"total_files"`
	TotalDecls       int                 `json:"total_decls"`
	MegatheoremCount int                 `json:"megatheorem_count"`
	AnnotatedCount   int                 `json:"annotated_count"`
	Labs             []FacetCount        `json:"labs,omitempty"`
	Repos            []RepoSummary       `json:"repos,omitempty"`
	Areas            []FacetCount        `json:"areas"`
	Kinds            []FacetCount        `json:"kinds"`
}

// DeclRecord is the compact JSON record stored under `decl:<uint32be>`.
type DeclRecord struct {
	ID      uint32          `json:"id"`
	Name    string          `json:"name"`
	Short   string          `json:"short"`
	Kind    string          `json:"kind"`
	Area    string          `json:"area"`
	Subarea string          `json:"subarea"`
	Module  string          `json:"module"`
	File    string          `json:"file"`
	Line    int             `json:"line"`
	Sig     string          `json:"sig,omitempty"`
	Doc     string          `json:"doc,omitempty"`
	Mega    bool            `json:"mega,omitempty"`
	Lab     string          `json:"lab,omitempty"`
	Repo    string          `json:"repo,omitempty"`
	URL     string          `json:"url,omitempty"`
	Refs    []leanparse.Ref `json:"refs,omitempty"`
}

// SearchQuery defines the parameters accepted by Engine.Search.
type SearchQuery struct {
	Q            string `json:"q"`
	Lab          string `json:"lab,omitempty"`
	Area         string `json:"area,omitempty"`
	Subarea      string `json:"subarea,omitempty"`
	Kind         string `json:"kind,omitempty"`
	MegaOnly     bool   `json:"megaOnly,omitempty"`
	CarriersOnly bool   `json:"carriersOnly,omitempty"`
	Sort         string `json:"sort,omitempty"`
	Limit        int    `json:"limit,omitempty"`
	Offset       int    `json:"offset,omitempty"`
}

// Facets contains live facet counts computed on uint32 docID lists.
type Facets struct {
	Labs         []FacetCount `json:"labs,omitempty"`
	Areas        []FacetCount `json:"areas"`
	Kinds        []FacetCount `json:"kinds"`
	Megatheorems int          `json:"megatheorems"`
	Carriers     int          `json:"carriers"`
}

// SearchResult is returned by Engine.Search.
type SearchResult struct {
	Hits       []DeclRecord `json:"hits"`
	Total      int          `json:"total"`
	Facets     Facets       `json:"facets"`
	ElapsedMs  float64      `json:"elapsedMs"`
	SearchMode string       `json:"searchMode,omitempty"` // "lexical" | "hybrid" | "semantic"
}

// StatsResult is returned by Engine.Stats.
type StatsResult struct {
	Manifest Manifest     `json:"manifest"`
	Labs     []FacetCount `json:"labs,omitempty"`
	Areas    []FacetCount `json:"areas"`
	Kinds    []FacetCount `json:"kinds"`
}

// ModuleResult is returned by Engine.Module.
type ModuleResult struct {
	Module string       `json:"module"`
	File   string       `json:"file"`
	Decls  []DeclRecord `json:"decls"`
}

// SubareaSummary summarizes a canonical L2 subarea inside an AreaAtlasEntry.
type SubareaSummary struct {
	Name         string `json:"name"`
	Decls        int    `json:"decls"`
	Megatheorems int    `json:"megatheorems"`
	Papers       int    `json:"papers"`
}

// AreaAtlasEntry describes a top-level mathematical area for the Atlas view.
type AreaAtlasEntry struct {
	Name         string           `json:"name"`
	Description  string           `json:"description,omitempty"`
	Decls        int              `json:"decls"`
	Files        int              `json:"files"`
	Megatheorems int              `json:"megatheorems"`
	Papers       int              `json:"papers"`
	Subareas     []SubareaSummary `json:"subareas"`
}

// PaperSummary describes a deduplicated cited work across PaperLib declarations.
type PaperSummary struct {
	ID           string   `json:"id"`
	Title        string   `json:"title"`
	Authors      string   `json:"authors,omitempty"`
	Year         int      `json:"year,omitempty"`
	DOI          string   `json:"doi,omitempty"`
	URL          string   `json:"url,omitempty"`
	Area         string   `json:"area,omitempty"`
	Subareas     []string `json:"subareas,omitempty"`
	Modules      []string `json:"modules,omitempty"`
	Decls        int      `json:"decls"`
	Megatheorems int      `json:"megatheorems"`
}

// AtlasData is stored under meta:atlas and returned by Engine.Atlas.
type AtlasData struct {
	Areas    []AreaAtlasEntry `json:"areas"`
	Featured []DeclRecord     `json:"featured"`
}

// AreaDetailResult is returned by Engine.AreaDetail.
type AreaDetailResult struct {
	Area      AreaAtlasEntry `json:"area"`
	Papers    []PaperSummary `json:"papers"`
	Landmarks []DeclRecord   `json:"landmarks"`
	ElapsedMS float64        `json:"elapsedMs"`
}

// PaperDetailResult is returned by Engine.PaperDetail.
type PaperDetailResult struct {
	Paper     PaperSummary `json:"paper"`
	Decls     []DeclRecord `json:"decls"`
	Total     int          `json:"total"`
	ElapsedMS float64      `json:"elapsedMs"`
}

// RandomMegaResult is returned by Engine.RandomMega.
type RandomMegaResult struct {
	Decl       *DeclRecord `json:"decl"`
	TotalMegas int         `json:"totalMegas"`
	ElapsedMS  float64     `json:"elapsedMs"`
}

func KeyDeclBlock(blockID uint32) []byte {
	k := make([]byte, 5+4)
	copy(k, "dblk:")
	binary.BigEndian.PutUint32(k[5:], blockID)
	return k
}

func KeyModRefs(module string) []byte {
	return []byte("modrefs:" + module)
}

func KeyTok(tok string) []byte {
	k := make([]byte, 4+len(tok))
	copy(k, "tok:")
	copy(k[4:], tok)
	return k
}

func KeyLab(lab string) []byte {
	return []byte("lab:" + lab)
}

func KeyArea(area string) []byte {
	return []byte("area:" + area)
}

func KeySubarea(area, subarea string) []byte {
	return []byte("subarea:" + area + "/" + subarea)
}

func KeyAreaPapers(area string) []byte {
	return []byte("area_papers:" + area)
}

func KeyPaperMeta(paperID string) []byte {
	return []byte("paper_meta:" + paperID)
}

func KeyPaperDecls(paperID string) []byte {
	return []byte("paper_decls:" + paperID)
}

func KeyKind(kind string) []byte {
	return []byte("kind:" + kind)
}

func KeyMod(module string) []byte {
	return []byte("mod:" + module)
}

// PaperID computes a deterministic compact identifier (`p_<10hex>`) for a
// bibliographic reference, keyed by normalized DOI when present or otherwise
// normalized Title+Year (falling back to URL).
func PaperID(ref leanparse.Ref) string {
	var canonical string
	if doi := strings.ToLower(strings.TrimSpace(ref.DOI)); doi != "" {
		canonical = "doi:" + doi
	} else if title := normalizePaperTitle(ref.Title); title != "" {
		canonical = "title:" + title + "|" + strconv.Itoa(ref.Year)
	} else if url := strings.ToLower(strings.TrimSpace(ref.URL)); url != "" {
		canonical = "url:" + url
	} else {
		return ""
	}
	sum := sha256.Sum256([]byte(canonical))
	return "p_" + hex.EncodeToString(sum[:5])
}

func normalizePaperTitle(s string) string {
	fields := strings.Fields(strings.ToLower(strings.TrimSpace(s)))
	return strings.Join(fields, " ")
}

func populateRefPaperIDs(refs []leanparse.Ref) {
	for i := range refs {
		if refs[i].PaperID == "" {
			refs[i].PaperID = PaperID(refs[i])
		}
	}
}

// EncodePostings encodes a strictly increasing uint32 slice using varint deltas.
func EncodePostings(ids []uint32) []byte {
	if len(ids) == 0 {
		return nil
	}
	buf := make([]byte, 0, len(ids)*2)
	var prev uint32
	for i, id := range ids {
		delta := id
		if i > 0 {
			delta = id - prev
		}
		buf = binary.AppendUvarint(buf, uint64(delta))
		prev = id
	}
	return buf
}

// DecodePostings decodes a varint-delta encoded uint32 posting list.
func DecodePostings(data []byte) ([]uint32, error) {
	if len(data) == 0 {
		return nil, nil
	}
	out := make([]uint32, 0, len(data)/2+1)
	var prev uint32
	for len(data) > 0 {
		v, n := binary.Uvarint(data)
		if n <= 0 {
			return nil, errors.New("corrupt varint posting list")
		}
		data = data[n:]
		cur := uint32(v)
		if len(out) > 0 {
			cur += prev
		}
		out = append(out, cur)
		prev = cur
	}
	return out, nil
}

// IntersectPostings intersects two sorted uint32 slices, returning a new slice.
func IntersectPostings(a, b []uint32) []uint32 {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	if len(a) > len(b) {
		a, b = b, a
	}
	out := make([]uint32, 0, len(a))
	// Use binary search when b is significantly larger than a.
	if len(b) > len(a)*4 {
		lo := 0
		for _, x := range a {
			idx := sort.Search(len(b)-lo, func(i int) bool { return b[lo+i] >= x })
			lo += idx
			if lo >= len(b) {
				break
			}
			if b[lo] == x {
				out = append(out, x)
				lo++
			}
		}
		return out
	}
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if a[i] == b[j] {
			out = append(out, a[i])
			i++
			j++
		} else if a[i] < b[j] {
			i++
		} else {
			j++
		}
	}
	return out
}

// IntersectCount counts the intersection cardinality of two sorted uint32 slices
// without allocating.
func IntersectCount(a, b []uint32) int {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	if len(a) > len(b) {
		a, b = b, a
	}
	count := 0
	if len(b) > len(a)*4 {
		lo := 0
		for _, x := range a {
			idx := sort.Search(len(b)-lo, func(i int) bool { return b[lo+i] >= x })
			lo += idx
			if lo >= len(b) {
				break
			}
			if b[lo] == x {
				count++
				lo++
			}
		}
		return count
	}
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if a[i] == b[j] {
			count++
			i++
			j++
		} else if a[i] < b[j] {
			i++
		} else {
			j++
		}
	}
	return count
}

// UnionPostings merges multiple sorted uint32 slices into a single sorted,
// deduplicated uint32 slice.
func UnionPostings(lists [][]uint32) []uint32 {
	total := 0
	nonEmpty := 0
	var single []uint32
	for _, l := range lists {
		if len(l) > 0 {
			total += len(l)
			nonEmpty++
			single = l
		}
	}
	if nonEmpty == 0 {
		return nil
	}
	if nonEmpty == 1 {
		out := make([]uint32, len(single))
		copy(out, single)
		return out
	}
	merged := make([]uint32, 0, total)
	for _, l := range lists {
		merged = append(merged, l...)
	}
	sort.Slice(merged, func(i, j int) bool { return merged[i] < merged[j] })
	w := 1
	for i := 1; i < len(merged); i++ {
		if merged[i] != merged[w-1] {
			merged[w] = merged[i]
			w++
		}
	}
	return merged[:w]
}

var stopwords = map[string]bool{
	"the": true, "and": true, "for": true, "that": true, "with": true,
	"from": true, "this": true, "into": true, "over": true, "are": true,
	"not": true, "all": true, "any": true, "has": true, "have": true,
	"let": true, "fun": true, "prop": true, "type": true, "true": true,
	"false": true, "iff": true, "imp": true, "eq": true, "ne": true,
	"le": true, "lt": true, "ge": true, "gt": true, "of": true, "in": true,
	"to": true, "by": true, "on": true, "at": true, "as": true, "is": true,
	"be": true, "or": true, "an": true, "it": true, "we": true, "if": true,
	"paperlib": true, "given": true, "where": true, "such": true, "when": true,
	"each": true, "every": true, "then": true, "than": true, "its": true,
}

// TokenizeQuery splits a user query into normalized lowercase search tokens,
// applying the same stopword filter used during indexing so Lean identifiers
// containing stopwords (e.g. `foo_iff_bar`, `mem_of_eq`) match reliably.
func TokenizeQuery(q string) []string {
	var out []string
	var fallback []string
	seen := make(map[string]struct{}, 8)
	add := func(tok string) {
		if len(tok) < 2 {
			return
		}
		if _, ok := seen[tok]; ok {
			return
		}
		seen[tok] = struct{}{}
		fallback = append(fallback, tok)
		if !stopwords[tok] {
			out = append(out, tok)
		}
	}
	for _, raw := range splitIdentifierText(q) {
		add(strings.ToLower(raw))
	}
	if len(out) == 0 {
		return fallback
	}
	return out
}

// TokenizeDecl extracts up to MaxTokensPerDecl prioritized search tokens for a DeclRecord.
func TokenizeDecl(d *DeclRecord) []string {
	return TokenizeDeclWithExtraRefs(d, nil)
}

// TokenizeDeclWithExtraRefs extracts up to MaxTokensPerDecl prioritized search
// tokens for d plus optional module-level fallback references (without storing
// those references on d).
func TokenizeDeclWithExtraRefs(d *DeclRecord, extraRefs []leanparse.Ref) []string {
	maxTokens := MaxTokensPerDecl
	if d.Kind == "manuscript" || d.Kind == "gap" || d.Kind == "discussion" || d.Kind == "pr" {
		maxTokens = MaxTokensPerRichDoc
	}
	tokens := make([]string, 0, maxTokens)
	seen := make(map[string]struct{}, maxTokens+8)
	add := func(tok string) bool {
		if len(tokens) >= maxTokens {
			return false
		}
		tok = strings.ToLower(tok)
		if len(tok) < 2 || len(tok) > 64 || stopwords[tok] {
			return true
		}
		if _, ok := seen[tok]; ok {
			return true
		}
		seen[tok] = struct{}{}
		tokens = append(tokens, tok)
		return len(tokens) < maxTokens
	}
	addText := func(s string) bool {
		if s == "" {
			return len(tokens) < maxTokens
		}
		for _, raw := range splitIdentifierText(s) {
			if !add(raw) {
				return false
			}
			for _, sub := range splitCamelCase(raw) {
				if !add(sub) {
					return false
				}
			}
		}
		return len(tokens) < maxTokens
	}

	// Priority order: short name, full name, refs (authors/title/year), extraRefs, area/subarea/module, doc, sig.
	if !addText(d.Short) {
		return tokens
	}
	if !addText(d.Name) {
		return tokens
	}
	for _, r := range d.Refs {
		if !addText(r.Authors) {
			return tokens
		}
		if !addText(r.Title) {
			return tokens
		}
		if r.Year > 0 {
			if !add(strconv.Itoa(r.Year)) {
				return tokens
			}
		}
	}
	for _, r := range extraRefs {
		if !addText(r.Authors) {
			return tokens
		}
		if !addText(r.Title) {
			return tokens
		}
		if r.Year > 0 {
			if !add(strconv.Itoa(r.Year)) {
				return tokens
			}
		}
	}
	if !addText(d.Area) {
		return tokens
	}
	if !addText(d.Subarea) {
		return tokens
	}
	if !addText(d.Module) {
		return tokens
	}
	if d.Kind == "gap" || d.Kind == "discussion" || d.Kind == "pr" {
		if !addText(d.Sig) {
			return tokens
		}
		addText(d.Doc)
		return tokens
	}
	if !addText(d.Doc) {
		return tokens
	}
	addText(d.Sig)
	return tokens
}

// splitIdentifierText splits text on non-alphanumeric separators (including '_', '.', '/').
func splitIdentifierText(s string) []string {
	var parts []string
	start := -1
	for i, r := range s {
		isWord := unicode.IsLetter(r) || unicode.IsDigit(r)
		if isWord {
			if start < 0 {
				start = i
			}
		} else if start >= 0 {
			parts = append(parts, s[start:i])
			start = -1
		}
	}
	if start >= 0 {
		parts = append(parts, s[start:])
	}
	return parts
}

// splitCamelCase splits camelCase / PascalCase / ACRONYMWord tokens into parts.
func splitCamelCase(s string) []string {
	if len(s) < 3 {
		return nil
	}
	runes := []rune(s)
	var parts []string
	start := 0
	for i := 1; i < len(runes); i++ {
		prev := runes[i-1]
		cur := runes[i]
		nextIsLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
		boundary := (unicode.IsLower(prev) && unicode.IsUpper(cur)) ||
			(unicode.IsUpper(prev) && unicode.IsUpper(cur) && nextIsLower) ||
			(unicode.IsDigit(prev) != unicode.IsDigit(cur))
		if boundary {
			if i > start {
				parts = append(parts, string(runes[start:i]))
			}
			start = i
		}
	}
	if start == 0 {
		return nil
	}
	if start < len(runes) {
		parts = append(parts, string(runes[start:]))
	}
	return parts
}
