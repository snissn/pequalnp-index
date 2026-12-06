package searchdb

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/snissn/pequalnp-index/tools/internal/leanparse"
	"github.com/snissn/gomap/TreeDB/iterator"
)

const (
	maxPrefixExpansionTokens = 32
	prefixExpandThreshold    = 25
	maxRankHydrate           = 250
)

// ReadStore is the minimal read-only TreeDB surface needed by Engine.
// Both *readonly.DB and *treedb.DB implement it.
type ReadStore interface {
	Get(key []byte) ([]byte, error)
	Iterator(start, end []byte) (iterator.Iterator, error)
	Close() error
}

// Engine executes fast posting-list queries and facet aggregations against a
// read-only TreeDB search index.
type Engine struct {
	db       ReadStore
	manifest Manifest

	mu           sync.RWMutex
	facetsLoaded bool
	labLists     map[string][]uint32
	areaLists    map[string][]uint32
	kindLists    map[string][]uint32
	megaList     []uint32
	carrierList  []uint32
	megaSet      map[uint32]struct{}
	carrierSet   map[uint32]struct{}
	modRefsCache map[string][]leanparse.Ref
	atlas        *AtlasData

	vecChecked bool
	vecMeta    *VectorMeta
	vecChunks  []vecDocChunk
}

// OpenEngine opens dir in read-only mode and initializes an Engine.
func OpenEngine(dir string) (*Engine, error) {
	db, err := OpenReadOnly(dir)
	if err != nil {
		return nil, err
	}
	eng, err := NewEngine(db)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return eng, nil
}

// NewEngine wraps an already-open ReadStore (such as *readonly.DB) and reads meta:manifest.
func NewEngine(db ReadStore) (*Engine, error) {
	if db == nil {
		return nil, errors.New("nil treedb")
	}
	raw, err := db.Get(KeyManifest)
	if err != nil {
		return nil, fmt.Errorf("read meta:manifest: %w", err)
	}
	if len(raw) == 0 {
		return nil, errors.New("missing meta:manifest in TreeDB")
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("parse meta:manifest: %w", err)
	}
	return &Engine{
		db:           db,
		manifest:     m,
		modRefsCache: make(map[string][]leanparse.Ref),
	}, nil
}

// Close closes the underlying TreeDB.
func (e *Engine) Close() error {
	if e == nil || e.db == nil {
		return nil
	}
	return e.db.Close()
}

// Manifest returns a copy of the loaded index manifest.
func (e *Engine) Manifest() Manifest {
	return e.manifest
}

// Stats returns the corpus manifest and top-level area/kind counts.
func (e *Engine) Stats() StatsResult {
	return StatsResult{
		Manifest: e.manifest,
		Labs:     e.manifest.Labs,
		Areas:    e.manifest.Areas,
		Kinds:    e.manifest.Kinds,
	}
}

func (e *Engine) loadPostings(key []byte) ([]uint32, error) {
	raw, err := e.db.Get(key)
	if err != nil || len(raw) == 0 {
		return nil, err
	}
	return DecodePostings(raw)
}

func (e *Engine) ensureFacets() error {
	e.mu.RLock()
	if e.facetsLoaded {
		e.mu.RUnlock()
		return nil
	}
	e.mu.RUnlock()

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.facetsLoaded {
		return nil
	}
	e.labLists = make(map[string][]uint32, len(e.manifest.Labs))
	for _, l := range e.manifest.Labs {
		ids, err := e.loadPostings(KeyLab(l.Name))
		if err != nil {
			return err
		}
		e.labLists[l.Name] = ids
	}
	e.areaLists = make(map[string][]uint32, len(e.manifest.Areas))
	for _, a := range e.manifest.Areas {
		ids, err := e.loadPostings(KeyArea(a.Name))
		if err != nil {
			return err
		}
		e.areaLists[a.Name] = ids
	}
	e.kindLists = make(map[string][]uint32, len(e.manifest.Kinds))
	for _, k := range e.manifest.Kinds {
		ids, err := e.loadPostings(KeyKind(k.Name))
		if err != nil {
			return err
		}
		e.kindLists[k.Name] = ids
	}
	mega, err := e.loadPostings(KeyMegaAll)
	if err != nil {
		return err
	}
	e.megaList = mega
	e.megaSet = make(map[uint32]struct{}, len(mega))
	for _, id := range mega {
		e.megaSet[id] = struct{}{}
	}
	carrier, err := e.loadPostings(KeyCarrierAll)
	if err != nil {
		return err
	}
	e.carrierList = carrier
	e.carrierSet = make(map[uint32]struct{}, len(carrier))
	for _, id := range carrier {
		e.carrierSet[id] = struct{}{}
	}
	e.facetsLoaded = true
	return nil
}

func (e *Engine) loadPrefixPostings(prefix string) (exact []uint32, expanded []uint32, err error) {
	exact, err = e.loadPostings(KeyTok(prefix))
	if err != nil {
		return nil, nil, err
	}
	if len(prefix) < 2 || len(exact) >= prefixExpandThreshold {
		return exact, exact, nil
	}
	lo := KeyTok(prefix)
	hi := make([]byte, len(lo)+1)
	copy(hi, lo)
	hi[len(lo)] = 0xff

	it, err := e.db.Iterator(lo, hi)
	if err != nil {
		return exact, exact, err
	}
	defer func() { _ = it.Close() }()

	lists := make([][]uint32, 0, 8)
	if len(exact) > 0 {
		lists = append(lists, exact)
	}
	scanned := 0
	for ; it.Valid() && scanned < maxPrefixExpansionTokens; it.Next() {
		k := string(it.Key())
		if !strings.HasPrefix(k, "tok:"+prefix) {
			break
		}
		if k == "tok:"+prefix {
			continue
		}
		ids, decErr := DecodePostings(it.Value())
		if decErr != nil {
			return nil, nil, decErr
		}
		if len(ids) > 0 {
			lists = append(lists, ids)
			scanned++
		}
	}
	if err := it.Error(); err != nil {
		return nil, nil, err
	}
	return exact, UnionPostings(lists), nil
}

// Search executes a full-text + faceted search query. Posting-list intersection
// and facet counting run strictly on uint32 docID lists before hydrating only
// the bounded result page.
func (e *Engine) Search(q SearchQuery) (SearchResult, error) {
	start := time.Now()
	if err := e.ensureFacets(); err != nil {
		return SearchResult{}, err
	}

	limit := q.Limit
	if limit <= 0 {
		limit = DefaultSearchLimit
	}
	if limit > MaxSearchLimit {
		limit = MaxSearchLimit
	}
	offset := q.Offset
	if offset < 0 {
		offset = 0
	}

	terms := TokenizeQuery(q.Q)
	var labFilter, areaFilter, subareaFilter, kindFilter, megaFilter, carrierFilter []uint32

	// Collect filter posting lists separately so facet histograms can be computed
	// disjunctively (excluding each facet's own active filter).
	if q.Lab != "" {
		ids := e.labLists[q.Lab]
		if len(ids) == 0 {
			return emptyResult(start), nil
		}
		labFilter = ids
	}
	if q.Area != "" {
		ids := e.areaLists[q.Area]
		if len(ids) == 0 {
			return emptyResult(start), nil
		}
		areaFilter = ids
		if q.Subarea != "" {
			subIDs, err := e.loadPostings(KeySubarea(q.Area, q.Subarea))
			if err != nil {
				return SearchResult{}, err
			}
			if len(subIDs) == 0 {
				return emptyResult(start), nil
			}
			subareaFilter = subIDs
		}
	}
	if q.Kind != "" {
		ids := e.kindLists[q.Kind]
		if len(ids) == 0 {
			return emptyResult(start), nil
		}
		kindFilter = ids
	}
	if q.MegaOnly {
		if len(e.megaList) == 0 {
			return emptyResult(start), nil
		}
		megaFilter = e.megaList
	}
	if q.CarriersOnly {
		if len(e.carrierList) == 0 {
			return emptyResult(start), nil
		}
		carrierFilter = e.carrierList
	}

	// Collect term posting lists (with bounded prefix expansion on the last term).
	var exactLastSet map[uint32]struct{}
	termLists := make([][]uint32, 0, len(terms))
	lexicalMiss := false
	for i, term := range terms {
		var ids []uint32
		var err error
		if i == len(terms)-1 {
			var exact []uint32
			exact, ids, err = e.loadPrefixPostings(term)
			if err != nil {
				return SearchResult{}, err
			}
			if len(exact) > 0 && len(exact) < len(ids) {
				exactLastSet = make(map[uint32]struct{}, len(exact))
				for _, id := range exact {
					exactLastSet[id] = struct{}{}
				}
			}
		} else {
			ids, err = e.loadPostings(KeyTok(term))
			if err != nil {
				return SearchResult{}, err
			}
		}
		if len(ids) == 0 {
			lexicalMiss = true
			break
		}
		termLists = append(termLists, ids)
	}

	buildLists := func(includeLab, includeArea, includeKind, includeMega, includeCarrier bool) [][]uint32 {
		out := make([][]uint32, 0, len(termLists)+6)
		if includeLab && labFilter != nil {
			out = append(out, labFilter)
		}
		if includeArea && areaFilter != nil {
			out = append(out, areaFilter)
			if subareaFilter != nil {
				out = append(out, subareaFilter)
			}
		}
		if includeKind && kindFilter != nil {
			out = append(out, kindFilter)
		}
		if includeMega && megaFilter != nil {
			out = append(out, megaFilter)
		}
		if includeCarrier && carrierFilter != nil {
			out = append(out, carrierFilter)
		}
		out = append(out, termLists...)
		return out
	}

	allLists := buildLists(true, true, true, true, true)

	// Browse mode ONLY when there is no query text and no active filters.
	if len(allLists) == 0 && len(terms) == 0 && strings.TrimSpace(q.Q) == "" {
		total := e.manifest.TotalDecls
		facets := Facets{
			Labs:         e.manifest.Labs,
			Areas:        e.manifest.Areas,
			Kinds:        e.manifest.Kinds,
			Megatheorems: len(e.megaList),
			Carriers:     len(e.carrierList),
		}
		if offset >= total {
			return SearchResult{
				Hits:      []DeclRecord{},
				Total:     total,
				Facets:    facets,
				ElapsedMs: elapsedMs(start),
			}, nil
		}
		end := min(total, offset+limit)
		pageIDs := make([]uint32, 0, end-offset)
		for id := uint32(offset + 1); id <= uint32(end); id++ {
			pageIDs = append(pageIDs, id)
		}
		hits, err := e.hydrateDecls(pageIDs, true)
		if err != nil {
			return SearchResult{}, err
		}
		return SearchResult{
			Hits:      hits,
			Total:     total,
			Facets:    facets,
			ElapsedMs: elapsedMs(start),
		}, nil
	}

	// Non-empty query whose tokens were all stopwords/too short -> 0 hits (never browse-all).
	if strings.TrimSpace(q.Q) != "" && len(terms) == 0 {
		return emptyResult(start), nil
	}

	// Compute disjunctive facet histograms (each facet excludes its own active
	// filter so selecting a Lab/Area/Kind never zeroes out sibling choices).
	var facets Facets
	if !lexicalMiss {
		facets = e.computeDisjunctiveFacets(
			buildLists(false, true, true, true, true),
			buildLists(true, false, true, true, true),
			buildLists(true, true, false, true, true),
			buildLists(true, true, true, false, true),
			buildLists(true, true, true, true, false),
		)
	}

	// Intersect smallest lists first.
	var candidates []uint32
	if !lexicalMiss {
		candidates, _ = intersectAllLists(allLists)
	}

	// Hybrid / Semantic vector retrieval via TreeDB-native Potion-8M int8 index.
	// Trigger when user entered a conceptual multi-word query or when lexical
	// search returned fewer than 10 matches.
	searchMode := "lexical"
	var vecRankBoost map[uint32]float64
	if len(terms) > 0 && (len(candidates) < 10 || len(terms) >= 2) {
		var allowedSet map[uint32]struct{}
		filterOnlyLists := make([][]uint32, 0, 5)
		if labFilter != nil {
			filterOnlyLists = append(filterOnlyLists, labFilter)
		}
		if areaFilter != nil {
			filterOnlyLists = append(filterOnlyLists, areaFilter)
			if subareaFilter != nil {
				filterOnlyLists = append(filterOnlyLists, subareaFilter)
			}
		}
		if kindFilter != nil {
			filterOnlyLists = append(filterOnlyLists, kindFilter)
		}
		if megaFilter != nil {
			filterOnlyLists = append(filterOnlyLists, megaFilter)
		}
		if carrierFilter != nil {
			filterOnlyLists = append(filterOnlyLists, carrierFilter)
		}
		if len(filterOnlyLists) > 0 {
			allowedIDs, _ := intersectAllLists(filterOnlyLists)
			if len(allowedIDs) > 0 {
				allowedSet = make(map[uint32]struct{}, len(allowedIDs))
				for _, id := range allowedIDs {
					allowedSet[id] = struct{}{}
				}
			}
		}
		if len(filterOnlyLists) == 0 || allowedSet != nil {
			vecHits, vErr := e.vectorSearch(terms, allowedSet, 80)
			if vErr == nil && len(vecHits) > 0 {
				vecRankBoost = make(map[uint32]float64, len(vecHits))
				if len(candidates) == 0 {
					searchMode = "semantic"
					candidates = make([]uint32, 0, len(vecHits))
					for rank, vh := range vecHits {
						candidates = append(candidates, vh.id)
						vecRankBoost[vh.id] = 40.0*float64(vh.score) + 60.0/float64(60+rank+1)
					}
					if !lexicalMiss {
						facets = e.computeDisjunctiveFacets(
							buildLists(false, true, true, true, true),
							buildLists(true, false, true, true, true),
							buildLists(true, true, false, true, true),
							buildLists(true, true, true, false, true),
							buildLists(true, true, true, true, false),
						)
					}
				} else {
					searchMode = "hybrid"
					seen := make(map[uint32]struct{}, len(candidates))
					for _, id := range candidates {
						seen[id] = struct{}{}
					}
					for rank, vh := range vecHits {
						vecRankBoost[vh.id] = 25.0*float64(vh.score) + 60.0/float64(60+rank+1)
						if _, exists := seen[vh.id]; !exists {
							candidates = append(candidates, vh.id)
							seen[vh.id] = struct{}{}
						}
					}
				}
			}
		}
	}

	if len(candidates) == 0 {
		return SearchResult{
			Hits:       []DeclRecord{},
			Total:      0,
			Facets:     facets,
			ElapsedMs:  elapsedMs(start),
			SearchMode: searchMode,
		}, nil
	}

	total := len(candidates)
	if offset >= total {
		return SearchResult{
			Hits:      []DeclRecord{},
			Total:     total,
			Facets:    facets,
			ElapsedMs: elapsedMs(start),
		}, nil
	}

	// Pre-rank candidates on uint32 IDs when there are many matches, then
	// hydrate only the bounded window.
	sortMode := strings.ToLower(strings.TrimSpace(q.Sort))
	if sortMode == "" {
		sortMode = "relevance"
	}

	if len(terms) == 0 && sortMode == "relevance" {
		// Pure filtered browse: paginate directly without hydrating extra docs.
		end := min(total, offset+limit)
		hits, err := e.hydrateDecls(candidates[offset:end], true)
		if err != nil {
			return SearchResult{}, err
		}
		return SearchResult{
			Hits:      hits,
			Total:     total,
			Facets:    facets,
			ElapsedMs: elapsedMs(start),
		}, nil
	}

	// Select top candidate IDs for hydration.
	windowCap := max(maxRankHydrate, offset+limit)
	selectedIDs := candidates
	if len(candidates) > windowCap {
		selectedIDs = e.selectTopIDs(candidates, termLists, exactLastSet, windowCap)
	}

	recs, err := e.hydrateDecls(selectedIDs, false)
	if err != nil {
		return SearchResult{}, err
	}

	hydrated := make([]scoredDecl, 0, len(recs))
	qLower := strings.ToLower(strings.TrimSpace(q.Q))
	idfSum := 0.0
	totalDocs := float64(max(1, e.manifest.TotalDecls))
	for _, tl := range termLists {
		idfSum += math.Log1p(totalDocs / float64(max(1, len(tl))))
	}

	for _, rec := range recs {
		id := rec.ID
		score := idfSum
		if exactLastSet != nil {
			if _, ok := exactLastSet[id]; ok {
				score += 4.0
			}
		}
		if qLower != "" {
			shortLow := strings.ToLower(rec.Short)
			nameLow := strings.ToLower(rec.Name)
			switch {
			case shortLow == qLower || nameLow == qLower:
				score += 100.0
			case strings.HasPrefix(shortLow, qLower):
				score += 50.0
			case strings.Contains(shortLow, qLower):
				score += 25.0
			case strings.Contains(nameLow, qLower):
				score += 15.0
			}
			for _, term := range terms {
				if shortLow == term {
					score += 20.0
				} else if strings.HasPrefix(shortLow, term) {
					score += 10.0
				} else if strings.Contains(shortLow, term) {
					score += 6.0
				}
			}
		}
		if rec.Mega {
			score += 3.0
		}
		if _, ok := e.carrierSet[id]; ok {
			score += 1.5
		}
		if vecRankBoost != nil {
			if vb, ok := vecRankBoost[id]; ok {
				score += vb
			}
		}
		hydrated = append(hydrated, scoredDecl{rec: rec, score: score})
	}

	switch sortMode {
	case "name":
		sort.Slice(hydrated, func(i, j int) bool {
			if hydrated[i].rec.Short != hydrated[j].rec.Short {
				return hydrated[i].rec.Short < hydrated[j].rec.Short
			}
			return hydrated[i].rec.Name < hydrated[j].rec.Name
		})
	case "area":
		sort.Slice(hydrated, func(i, j int) bool {
			if hydrated[i].rec.Area != hydrated[j].rec.Area {
				return hydrated[i].rec.Area < hydrated[j].rec.Area
			}
			if hydrated[i].rec.Subarea != hydrated[j].rec.Subarea {
				return hydrated[i].rec.Subarea < hydrated[j].rec.Subarea
			}
			return hydrated[i].rec.Short < hydrated[j].rec.Short
		})
	default: // relevance
		sort.Slice(hydrated, func(i, j int) bool {
			if hydrated[i].score != hydrated[j].score {
				return hydrated[i].score > hydrated[j].score
			}
			if len(hydrated[i].rec.Short) != len(hydrated[j].rec.Short) {
				return len(hydrated[i].rec.Short) < len(hydrated[j].rec.Short)
			}
			return hydrated[i].rec.ID < hydrated[j].rec.ID
		})
	}

	if offset >= len(hydrated) {
		return SearchResult{
			Hits:      []DeclRecord{},
			Total:     total,
			Facets:    facets,
			ElapsedMs: elapsedMs(start),
		}, nil
	}
	end := min(len(hydrated), offset+limit)
	hits := make([]DeclRecord, 0, end-offset)
	for _, s := range hydrated[offset:end] {
		hits = append(hits, s.rec)
	}
	if err := e.attachModRefs(hits); err != nil {
		return SearchResult{}, err
	}
	return SearchResult{
		Hits:       hits,
		Total:      total,
		Facets:     facets,
		ElapsedMs:  elapsedMs(start),
		SearchMode: searchMode,
	}, nil
}

type scoredDecl struct {
	rec   DeclRecord
	score float64
}

func (e *Engine) selectTopIDs(candidates []uint32, _ [][]uint32, exactLastSet map[uint32]struct{}, capN int) []uint32 {
	type idScore struct {
		id    uint32
		score int
	}
	scored := make([]idScore, len(candidates))
	for i, id := range candidates {
		s := 0
		if exactLastSet != nil {
			if _, ok := exactLastSet[id]; ok {
				s += 8
			}
		}
		if _, ok := e.megaSet[id]; ok {
			s += 4
		}
		if _, ok := e.carrierSet[id]; ok {
			s += 2
		}
		scored[i] = idScore{id: id, score: s}
	}
	sort.Slice(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		return scored[i].id < scored[j].id
	})
	if len(scored) > capN {
		scored = scored[:capN]
	}
	out := make([]uint32, len(scored))
	for i, s := range scored {
		out[i] = s.id
	}
	return out
}

func intersectAllLists(lists [][]uint32) ([]uint32, bool) {
	if len(lists) == 0 {
		return nil, true
	}
	ordered := make([][]uint32, len(lists))
	copy(ordered, lists)
	sort.Slice(ordered, func(i, j int) bool { return len(ordered[i]) < len(ordered[j]) })
	cur := ordered[0]
	for i := 1; i < len(ordered); i++ {
		cur = IntersectPostings(cur, ordered[i])
		if len(cur) == 0 {
			return nil, false
		}
	}
	return cur, false
}

func (e *Engine) computeDisjunctiveFacets(labBaseLists, areaBaseLists, kindBaseLists, megaBaseLists, carrierBaseLists [][]uint32) Facets {
	var labs []FacetCount
	if labBase, all := intersectAllLists(labBaseLists); all {
		labs = e.manifest.Labs
	} else if len(labBase) > 0 {
		labs = make([]FacetCount, 0, len(e.manifest.Labs))
		for _, l := range e.manifest.Labs {
			c := IntersectCount(labBase, e.labLists[l.Name])
			if c > 0 {
				labs = append(labs, FacetCount{Name: l.Name, Count: c})
			}
		}
		sort.Slice(labs, func(i, j int) bool {
			if labs[i].Count != labs[j].Count {
				return labs[i].Count > labs[j].Count
			}
			return labs[i].Name < labs[j].Name
		})
	} else {
		labs = []FacetCount{}
	}

	var areas []FacetCount
	if areaBase, all := intersectAllLists(areaBaseLists); all {
		areas = e.manifest.Areas
	} else if len(areaBase) > 0 {
		areas = make([]FacetCount, 0, len(e.manifest.Areas))
		for _, a := range e.manifest.Areas {
			c := IntersectCount(areaBase, e.areaLists[a.Name])
			if c > 0 {
				areas = append(areas, FacetCount{Name: a.Name, Count: c})
			}
		}
		sort.Slice(areas, func(i, j int) bool {
			if areas[i].Count != areas[j].Count {
				return areas[i].Count > areas[j].Count
			}
			return areas[i].Name < areas[j].Name
		})
	} else {
		areas = []FacetCount{}
	}

	var kinds []FacetCount
	if kindBase, all := intersectAllLists(kindBaseLists); all {
		kinds = e.manifest.Kinds
	} else if len(kindBase) > 0 {
		kinds = make([]FacetCount, 0, len(e.manifest.Kinds))
		for _, k := range e.manifest.Kinds {
			c := IntersectCount(kindBase, e.kindLists[k.Name])
			if c > 0 {
				kinds = append(kinds, FacetCount{Name: k.Name, Count: c})
			}
		}
		sort.Slice(kinds, func(i, j int) bool {
			if kinds[i].Count != kinds[j].Count {
				return kinds[i].Count > kinds[j].Count
			}
			return kinds[i].Name < kinds[j].Name
		})
	} else {
		kinds = []FacetCount{}
	}

	megaCount := 0
	if megaBase, all := intersectAllLists(megaBaseLists); all {
		megaCount = len(e.megaList)
	} else if len(megaBase) > 0 {
		megaCount = IntersectCount(megaBase, e.megaList)
	}

	carrierCount := 0
	if carrierBase, all := intersectAllLists(carrierBaseLists); all {
		carrierCount = len(e.carrierList)
	} else if len(carrierBase) > 0 {
		carrierCount = IntersectCount(carrierBase, e.carrierList)
	}

	return Facets{
		Labs:         labs,
		Areas:        areas,
		Kinds:        kinds,
		Megatheorems: megaCount,
		Carriers:     carrierCount,
	}
}

// hydrateDecls fetches declarations for ids by grouping requests by blockID
// (`dblk:<uint32be((id-1)/64)>`) so each 64-decl block is read and decoded at
// most once. When includeModRefs is true, empty DeclRecord.Refs are lazily
// populated from `modrefs:<module>`.
func (e *Engine) hydrateDecls(ids []uint32, includeModRefs bool) ([]DeclRecord, error) {
	if len(ids) == 0 {
		return []DeclRecord{}, nil
	}
	blocks := make(map[uint32][]DeclRecord, len(ids)/4+1)
	for _, id := range ids {
		if id == 0 {
			return nil, errors.New("invalid decl id 0")
		}
		blockID := (id - 1) / DeclBlockSize
		if _, ok := blocks[blockID]; ok {
			continue
		}
		raw, err := e.db.Get(KeyDeclBlock(blockID))
		if err != nil {
			return nil, fmt.Errorf("get decl block %d: %w", blockID, err)
		}
		if len(raw) == 0 {
			return nil, fmt.Errorf("missing decl block %d (for id %d)", blockID, id)
		}
		var blk []DeclRecord
		if err := json.Unmarshal(raw, &blk); err != nil {
			return nil, fmt.Errorf("unmarshal decl block %d: %w", blockID, err)
		}
		blocks[blockID] = blk
	}

	out := make([]DeclRecord, 0, len(ids))
	for _, id := range ids {
		blockID := (id - 1) / DeclBlockSize
		slot := int((id - 1) % DeclBlockSize)
		blk := blocks[blockID]
		if slot < 0 || slot >= len(blk) {
			return nil, fmt.Errorf("decl id %d out of range for block %d (len=%d)", id, blockID, len(blk))
		}
		rec := blk[slot]
		if len(rec.Refs) > 0 {
			populateRefPaperIDs(rec.Refs)
		}
		out = append(out, rec)
	}
	if includeModRefs {
		if err := e.attachModRefs(out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (e *Engine) attachModRefs(recs []DeclRecord) error {
	for i := range recs {
		if len(recs[i].Refs) > 0 || recs[i].Module == "" {
			continue
		}
		refs, err := e.getModRefs(recs[i].Module)
		if err != nil {
			return err
		}
		if len(refs) > 0 {
			recs[i].Refs = refs
		}
	}
	return nil
}

func (e *Engine) getModRefs(module string) ([]leanparse.Ref, error) {
	e.mu.RLock()
	refs, cached := e.modRefsCache[module]
	e.mu.RUnlock()
	if cached {
		return refs, nil
	}
	raw, err := e.db.Get(KeyModRefs(module))
	if err != nil {
		return nil, fmt.Errorf("get modrefs %s: %w", module, err)
	}
	var decoded []leanparse.Ref
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &decoded); err != nil {
			return nil, fmt.Errorf("unmarshal modrefs %s: %w", module, err)
		}
		populateRefPaperIDs(decoded)
	}
	e.mu.Lock()
	e.modRefsCache[module] = decoded
	e.mu.Unlock()
	return decoded, nil
}

// Module returns all declarations indexed for the given Lean module name.
func (e *Engine) Module(module string) (ModuleResult, error) {
	ids, err := e.loadPostings(KeyMod(module))
	if err != nil {
		return ModuleResult{}, err
	}
	decls, err := e.hydrateDecls(ids, true)
	if err != nil {
		return ModuleResult{}, err
	}
	file := ""
	if len(decls) > 0 {
		file = decls[0].File
	}
	return ModuleResult{
		Module: module,
		File:   file,
		Decls:  decls,
	}, nil
}

// Atlas reads and caches meta:atlas containing all mathematical areas,
// subarea summaries, and featured landmark megatheorems.
func (e *Engine) Atlas() (*AtlasData, error) {
	e.mu.RLock()
	if e.atlas != nil {
		atlas := e.atlas
		e.mu.RUnlock()
		return atlas, nil
	}
	e.mu.RUnlock()

	raw, err := e.db.Get(KeyAtlas)
	if err != nil {
		return nil, fmt.Errorf("read meta:atlas: %w", err)
	}
	if len(raw) == 0 {
		return nil, errors.New("missing meta:atlas in TreeDB")
	}
	var atlas AtlasData
	if err := json.Unmarshal(raw, &atlas); err != nil {
		return nil, fmt.Errorf("parse meta:atlas: %w", err)
	}
	if atlas.Areas == nil {
		atlas.Areas = []AreaAtlasEntry{}
	}
	if atlas.Featured == nil {
		atlas.Featured = []DeclRecord{}
	}
	for i := range atlas.Featured {
		if len(atlas.Featured[i].Refs) > 0 {
			populateRefPaperIDs(atlas.Featured[i].Refs)
		}
	}

	e.mu.Lock()
	e.atlas = &atlas
	e.mu.Unlock()
	return &atlas, nil
}

// AreaDetail returns area metadata, top cited papers (optionally filtered to
// subarea), and up to 24 landmark megatheorems (falling back to carriers/defs
// when an area/subarea has 0 megatheorems).
func (e *Engine) AreaDetail(area string, subarea string) (*AreaDetailResult, error) {
	start := time.Now()
	if area == "" {
		return nil, errors.New("area is required")
	}
	atlas, err := e.Atlas()
	if err != nil {
		return nil, err
	}
	var areaEntry AreaAtlasEntry
	found := false
	for _, a := range atlas.Areas {
		if a.Name == area {
			areaEntry = a
			found = true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("unknown area %q", area)
	}

	var papers []PaperSummary
	rawPapers, err := e.db.Get(KeyAreaPapers(area))
	if err != nil {
		return nil, fmt.Errorf("read area_papers %s: %w", area, err)
	}
	if len(rawPapers) > 0 {
		if err := json.Unmarshal(rawPapers, &papers); err != nil {
			return nil, fmt.Errorf("parse area_papers %s: %w", area, err)
		}
	}
	if subarea != "" && len(papers) > 0 {
		filtered := make([]PaperSummary, 0, len(papers))
		for _, p := range papers {
			for _, s := range p.Subareas {
				if s == subarea {
					filtered = append(filtered, p)
					break
				}
			}
		}
		papers = filtered
	}
	if papers == nil {
		papers = []PaperSummary{}
	}

	if err := e.ensureFacets(); err != nil {
		return nil, err
	}
	scopeIDs := e.areaLists[area]
	if subarea != "" {
		subIDs, err := e.loadPostings(KeySubarea(area, subarea))
		if err != nil {
			return nil, err
		}
		scopeIDs = IntersectPostings(scopeIDs, subIDs)
	}

	const maxLandmarks = 24
	landmarkIDs := IntersectPostings(e.megaList, scopeIDs)
	if len(landmarkIDs) == 0 {
		landmarkIDs = IntersectPostings(e.carrierList, scopeIDs)
	}
	if len(landmarkIDs) == 0 {
		landmarkIDs = IntersectPostings(e.kindLists["def"], scopeIDs)
	}
	if len(landmarkIDs) == 0 {
		landmarkIDs = scopeIDs
	}
	if len(landmarkIDs) > maxLandmarks {
		landmarkIDs = landmarkIDs[:maxLandmarks]
	}
	landmarks, err := e.hydrateDecls(landmarkIDs, true)
	if err != nil {
		return nil, err
	}

	return &AreaDetailResult{
		Area:      areaEntry,
		Papers:    papers,
		Landmarks: landmarks,
		ElapsedMS: elapsedMs(start),
	}, nil
}

// PaperDetail returns metadata and hydrated declarations for a cited paper,
// sorted with megatheorems first, then structures/classes/inductives, then
// defs/theorems.
func (e *Engine) PaperDetail(paperID string, limit int) (*PaperDetailResult, error) {
	start := time.Now()
	if paperID == "" {
		return nil, errors.New("paper id is required")
	}
	if limit <= 0 {
		limit = 60
	}
	if limit > 120 {
		limit = 120
	}

	metaRaw, err := e.db.Get(KeyPaperMeta(paperID))
	if err != nil {
		return nil, fmt.Errorf("read paper_meta %s: %w", paperID, err)
	}
	if len(metaRaw) == 0 {
		return nil, fmt.Errorf("paper %q not found", paperID)
	}
	var paper PaperSummary
	if err := json.Unmarshal(metaRaw, &paper); err != nil {
		return nil, fmt.Errorf("parse paper_meta %s: %w", paperID, err)
	}

	ids, err := e.loadPostings(KeyPaperDecls(paperID))
	if err != nil {
		return nil, fmt.Errorf("read paper_decls %s: %w", paperID, err)
	}
	if err := e.ensureFacets(); err != nil {
		return nil, err
	}

	selectedIDs := ids
	if len(selectedIDs) > limit {
		// Pre-rank on uint32 sets (megatheorems, then carriers, then others)
		// before hydrating so we avoid reading unnecessary blocks.
		type rankedID struct {
			id   uint32
			rank int
		}
		ranked := make([]rankedID, len(ids))
		for i, id := range ids {
			r := 2
			if _, ok := e.megaSet[id]; ok {
				r = 0
			} else if _, ok := e.carrierSet[id]; ok {
				r = 1
			}
			ranked[i] = rankedID{id: id, rank: r}
		}
		sort.Slice(ranked, func(i, j int) bool {
			if ranked[i].rank != ranked[j].rank {
				return ranked[i].rank < ranked[j].rank
			}
			return ranked[i].id < ranked[j].id
		})
		capN := min(len(ranked), max(limit, 120))
		selectedIDs = make([]uint32, capN)
		for i := 0; i < capN; i++ {
			selectedIDs[i] = ranked[i].id
		}
	}

	decls, err := e.hydrateDecls(selectedIDs, true)
	if err != nil {
		return nil, err
	}
	sort.Slice(decls, func(i, j int) bool {
		ri := paperDeclRank(decls[i])
		rj := paperDeclRank(decls[j])
		if ri != rj {
			return ri < rj
		}
		return decls[i].ID < decls[j].ID
	})
	if len(decls) > limit {
		decls = decls[:limit]
	}

	total := paper.Decls
	if len(ids) > total {
		total = len(ids)
	}
	return &PaperDetailResult{
		Paper:     paper,
		Decls:     decls,
		Total:     total,
		ElapsedMS: elapsedMs(start),
	}, nil
}

func paperDeclRank(d DeclRecord) int {
	if d.Mega || d.Kind == "megatheorem" {
		return 0
	}
	switch d.Kind {
	case "structure", "class", "inductive":
		return 1
	case "def", "abbrev":
		return 2
	case "theorem", "lemma":
		return 3
	default:
		return 4
	}
}

// RandomMega picks a deterministic (or time-seeded when seed == 0) megatheorem
// across the corpus or within a specific area.
func (e *Engine) RandomMega(area string, seed uint64) (*RandomMegaResult, error) {
	start := time.Now()
	if err := e.ensureFacets(); err != nil {
		return nil, err
	}
	pool := e.megaList
	if area != "" {
		pool = IntersectPostings(e.megaList, e.areaLists[area])
	}
	if len(pool) == 0 {
		return &RandomMegaResult{
			Decl:       nil,
			TotalMegas: 0,
			ElapsedMS:  elapsedMs(start),
		}, nil
	}
	if seed == 0 {
		seed = uint64(time.Now().UnixNano())
	}
	idx := int(seed % uint64(len(pool)))
	recs, err := e.hydrateDecls([]uint32{pool[idx]}, true)
	if err != nil {
		return nil, err
	}
	var decl *DeclRecord
	if len(recs) > 0 {
		d := recs[0]
		decl = &d
	}
	return &RandomMegaResult{
		Decl:       decl,
		TotalMegas: len(pool),
		ElapsedMS:  elapsedMs(start),
	}, nil
}

func emptyResult(start time.Time) SearchResult {
	return SearchResult{
		Hits:  []DeclRecord{},
		Total: 0,
		Facets: Facets{
			Areas: []FacetCount{},
			Kinds: []FacetCount{},
		},
		ElapsedMs: elapsedMs(start),
	}
}

func elapsedMs(start time.Time) float64 {
	return float64(time.Since(start).Microseconds()) / 1000.0
}
