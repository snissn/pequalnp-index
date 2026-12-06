//go:build !(js && wasm)

package searchdb

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/snissn/pequalnp-index/tools/internal/leanparse"
	treedb "github.com/snissn/gomap/TreeDB"
)

// SourceSpec describes one upstream frontier AI lab repository to index.
type SourceSpec struct {
	ID              string `json:"id"`
	Lab             string `json:"lab"`
	Repo            string `json:"repo"`
	Branch          string `json:"branch,omitempty"`
	Mode            string `json:"mode"` // deepmind-paperlib | deepmind-era-papers | openai-math | anthropic-projects | axiom-paper
	Dir             string `json:"dir"`
	CommitSHA       string `json:"commit_sha,omitempty"`
	Description     string `json:"description,omitempty"`
	MaxDeclsPerFile int    `json:"max_decls_per_file,omitempty"`
}

// BuildOptions controls TreeDB index construction from one or more repositories.
type BuildOptions struct {
	RepoDir         string
	Sources         []SourceSpec
	WorkDir         string
	CommitSHA       string
	Workers         int
	MaxDeclsPerFile int
	SemanticDocsOut string
}

type fileTask struct {
	srcIdx  int
	relPath string
	absPath string
}

type parsedFileResult struct {
	srcIdx  int
	relPath string
	decls   []leanparse.Decl
	err     error
}

const (
	maxDeclsPerPaper             = 500
	maxSubareasPerPaper          = 8
	maxModulesPerPaper           = 12
	maxPapersPerArea             = 150
	maxSubareasPerArea           = 40
	maxFeaturedMegas             = 12
	maxFeaturedCandidatesPerArea = 4
)

type paperAccum struct {
	id           string
	title        string
	authors      string
	year         int
	doi          string
	url          string
	decls        []uint32
	extraMegas   []uint32
	totalDecls   int
	megatheorems int
	areaCounts   map[string]int
	subareas     []string
	subareaSet   map[string]struct{}
	modules      []string
	moduleSet    map[string]struct{}
}

func (p *paperAccum) primaryArea() string {
	bestArea := ""
	bestCount := -1
	for area, c := range p.areaCounts {
		if c > bestCount || (c == bestCount && area < bestArea) {
			bestArea = area
			bestCount = c
		}
	}
	return bestArea
}

func (p *paperAccum) summary(areaOverride string, declsOverride, megasOverride int) PaperSummary {
	title := p.title
	if title == "" {
		if p.doi != "" {
			title = p.doi
		} else {
			title = p.url
		}
	}
	area := areaOverride
	if area == "" {
		area = p.primaryArea()
	}
	decls := p.totalDecls
	megas := p.megatheorems
	if declsOverride >= 0 {
		decls = declsOverride
	}
	if megasOverride >= 0 {
		megas = megasOverride
	}
	var subareas []string
	if len(p.subareas) > 0 {
		subareas = make([]string, len(p.subareas))
		copy(subareas, p.subareas)
		sort.Strings(subareas)
	}
	var modules []string
	if len(p.modules) > 0 {
		modules = make([]string, len(p.modules))
		copy(modules, p.modules)
		sort.Strings(modules)
	}
	return PaperSummary{
		ID:           p.id,
		Title:        title,
		Authors:      p.authors,
		Year:         p.year,
		DOI:          p.doi,
		URL:          p.url,
		Area:         area,
		Subareas:     subareas,
		Modules:      modules,
		Decls:        decls,
		Megatheorems: megas,
	}
}

func (p *paperAccum) finalDeclIDs() []uint32 {
	if len(p.extraMegas) == 0 {
		return p.decls
	}
	// Ensure extraMegas are preserved within maxDeclsPerPaper.
	keepRegular := maxDeclsPerPaper - len(p.extraMegas)
	if keepRegular < 0 {
		keepRegular = 0
	}
	if keepRegular > len(p.decls) {
		keepRegular = len(p.decls)
	}
	out := make([]uint32, 0, keepRegular+len(p.extraMegas))
	out = append(out, p.decls[:keepRegular]...)
	out = append(out, p.extraMegas...)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	// Deduplicate in place.
	w := 1
	for i := 1; i < len(out); i++ {
		if out[i] != out[w-1] {
			out[w] = out[i]
			w++
		}
	}
	if w > maxDeclsPerPaper {
		w = maxDeclsPerPaper
	}
	return out[:w]
}

type areaPaperStat struct {
	decls int
	megas int
}

type featuredCandidate struct {
	rec   DeclRecord
	score int
}

func insertFeaturedCandidate(pool []featuredCandidate, cand featuredCandidate) []featuredCandidate {
	pool = append(pool, cand)
	sort.Slice(pool, func(i, j int) bool {
		if pool[i].score != pool[j].score {
			return pool[i].score > pool[j].score
		}
		return pool[i].rec.ID < pool[j].rec.ID
	})
	if len(pool) > maxFeaturedCandidatesPerArea {
		pool = pool[:maxFeaturedCandidatesPerArea]
	}
	return pool
}

// selectFileDecls keeps all landmark type/megatheorem declarations (structure,
// class, inductive, abbrev, megatheorem, axiom) and fills up to maxPerFile
// prioritizing explicitly annotated decls, defs, and documented theorems/lemmas
// in source order.
func selectFileDecls(decls []leanparse.Decl, maxPerFile int) []leanparse.Decl {
	if maxPerFile <= 0 || len(decls) <= maxPerFile {
		return decls
	}
	keep := make([]bool, len(decls))
	kept := 0
	for i, d := range decls {
		switch d.Kind {
		case "structure", "class", "inductive", "abbrev", "megatheorem", "axiom":
			keep[i] = true
			kept++
		default:
			if d.Mega {
				keep[i] = true
				kept++
			}
		}
	}
	fillPass := func(match func(leanparse.Decl) bool) {
		for i, d := range decls {
			if kept >= maxPerFile {
				return
			}
			if keep[i] || !match(d) {
				continue
			}
			keep[i] = true
			kept++
		}
	}
	fillPass(func(d leanparse.Decl) bool { return len(d.Refs) > 0 && d.Kind == "def" })
	fillPass(func(d leanparse.Decl) bool { return len(d.Refs) > 0 })
	fillPass(func(d leanparse.Decl) bool { return d.Kind == "def" && d.Doc != "" })
	fillPass(func(d leanparse.Decl) bool { return d.Kind == "def" })
	fillPass(func(d leanparse.Decl) bool { return (d.Kind == "theorem" || d.Kind == "lemma") && d.Doc != "" })
	fillPass(func(d leanparse.Decl) bool { return true })

	out := make([]leanparse.Decl, 0, kept)
	for i, d := range decls {
		if keep[i] {
			out = append(out, d)
		}
	}
	return out
}

// BuildIndex parses Lean 4 files and manuscripts across opts.Sources (or
// opts.RepoDir when Sources is empty), writes a compacted TreeDB database into
// opts.WorkDir, and returns the resulting Manifest.
func BuildIndex(opts BuildOptions) (*Manifest, error) {
	if opts.WorkDir == "" || (opts.RepoDir == "" && len(opts.Sources) == 0) {
		return nil, fmt.Errorf("WorkDir and either RepoDir or Sources are required")
	}
	if err := os.MkdirAll(opts.WorkDir, 0o755); err != nil {
		return nil, fmt.Errorf("create work dir: %w", err)
	}

	sources := opts.Sources
	if len(sources) == 0 {
		sources = []SourceSpec{{
			ID:              "deepmind-formal-papers",
			Lab:             "Google DeepMind",
			Repo:            "google-deepmind/formal-papers",
			Branch:          "main",
			Mode:            "deepmind-paperlib",
			Dir:             opts.RepoDir,
			CommitSHA:       opts.CommitSHA,
			MaxDeclsPerFile: opts.MaxDeclsPerFile,
		}}
	}

	// Load taxonomy & annotations from the deepmind-paperlib source (if present),
	// falling back to RepoDir or empty taxonomy.
	taxDir := opts.RepoDir
	annDir := opts.RepoDir
	for _, s := range sources {
		if s.Mode == "deepmind-paperlib" && s.Dir != "" {
			taxDir = s.Dir
			annDir = s.Dir
			break
		}
	}
	if taxDir == "" {
		taxDir = "."
	}
	tax, err := leanparse.LoadTaxonomy(taxDir)
	if err != nil {
		return nil, fmt.Errorf("load taxonomy: %w", err)
	}
	var ann *leanparse.AnnotationIndex
	if annDir != "" {
		ann, err = leanparse.LoadAnnotations(annDir)
		if err != nil {
			return nil, fmt.Errorf("load annotations: %w", err)
		}
	}

	var tasks []fileTask
	type extraDeclTask struct {
		srcIdx int
		decl   leanparse.Decl
	}
	var extraDecls []extraDeclTask
	repoSummaries := make([]RepoSummary, len(sources))

	walkLeanFiles := func(srcIdx int, rootDir, repoRoot string) error {
		return filepath.WalkDir(rootDir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				if os.IsNotExist(walkErr) {
					return nil
				}
				return walkErr
			}
			if d.IsDir() {
				name := d.Name()
				if strings.HasPrefix(name, ".") || name == ".lake" || name == "lake-packages" || name == "build" {
					return filepath.SkipDir
				}
				return nil
			}
			name := d.Name()
			if !strings.HasSuffix(name, ".lean") || name == "lakefile.lean" {
				return nil
			}
			rel, err := filepath.Rel(repoRoot, path)
			if err != nil {
				return err
			}
			tasks = append(tasks, fileTask{
				srcIdx:  srcIdx,
				relPath: filepath.ToSlash(rel),
				absPath: path,
			})
			repoSummaries[srcIdx].Files++
			return nil
		})
	}

	for i, src := range sources {
		branch := src.Branch
		if branch == "" {
			branch = "main"
		}
		sources[i].Branch = branch
		repoSummaries[i] = RepoSummary{
			ID:          src.ID,
			Lab:         src.Lab,
			Repo:        src.Repo,
			Branch:      branch,
			CommitSHA:   src.CommitSHA,
			Description: src.Description,
		}
		if src.Dir == "" {
			continue
		}
		switch src.Mode {
		case "pequalnp":
			// Index research notes under notes/*.md
			if entries, err := os.ReadDir(filepath.Join(src.Dir, "notes")); err == nil {
				for _, e := range entries {
					if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
						continue
					}
					rel := "notes/" + e.Name()
					raw, rerr := os.ReadFile(filepath.Join(src.Dir, "notes", e.Name()))
					if rerr != nil {
						continue
					}
					title := strings.TrimSuffix(e.Name(), ".md")
					abstract := ""
					for _, line := range strings.Split(string(raw), "\n") {
						t := strings.TrimSpace(line)
						if strings.HasPrefix(t, "# ") {
							title = strings.TrimSpace(strings.TrimPrefix(t, "# "))
						} else if t != "" && !strings.HasPrefix(t, "#") && !strings.HasPrefix(t, "```") && abstract == "" {
							abstract = t
						}
					}
					if len(abstract) > 340 {
						abstract = abstract[:337] + "..."
					}
					url := fmt.Sprintf("https://github.com/%s/blob/%s/%s", src.Repo, branch, rel)
					extraDecls = append(extraDecls, extraDeclTask{
						srcIdx: i,
						decl: leanparse.Decl{
							Name:    title,
							Short:   title,
							Kind:    "note",
							Area:    "Notes",
							Subarea: "ResearchNotes",
							Module:  "notes",
							File:    rel,
							Line:    1,
							Doc:     abstract,
							Lab:     src.Lab,
							Repo:    src.Repo,
							URL:     url,
						},
					})
					repoSummaries[i].Manuscripts++
				}
			}
			// Walk all Lean 4 files under lean/PEqualNP/
			if err := walkLeanFiles(i, filepath.Join(src.Dir, "lean", "PEqualNP"), src.Dir); err != nil {
				return nil, fmt.Errorf("walk %s lean/PEqualNP: %w", src.Repo, err)
			}
		case "deepmind-paperlib":
			if err := walkLeanFiles(i, filepath.Join(src.Dir, "PaperLib"), src.Dir); err != nil {
				return nil, fmt.Errorf("walk %s PaperLib: %w", src.Repo, err)
			}
		case "openai-math":
			// 1. Parse all 736 manuscripts from CONTENTS.md (with PDF URLs & abstracts).
			ms, err := leanparse.ParseOpenAIContents(filepath.Join(src.Dir, "CONTENTS.md"), src.Repo, branch)
			if err != nil {
				return nil, fmt.Errorf("parse %s CONTENTS.md: %w", src.Repo, err)
			}
			for _, d := range ms {
				extraDecls = append(extraDecls, extraDeclTask{srcIdx: i, decl: d})
				repoSummaries[i].Manuscripts++
			}
			// 2. Parse Lean 4 formalizations under lean/.
			if err := walkLeanFiles(i, filepath.Join(src.Dir, "lean"), src.Dir); err != nil {
				return nil, fmt.Errorf("walk %s lean/: %w", src.Repo, err)
			}
		case "anthropic-projects":
			entries, err := os.ReadDir(src.Dir)
			if err != nil {
				return nil, fmt.Errorf("readdir %s: %w", src.Repo, err)
			}
			for _, e := range entries {
				if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
					continue
				}
				projDir := filepath.Join(src.Dir, e.Name())
				if d := leanparse.ParseProjectReadme(projDir, e.Name(), src.Repo, branch, src.Lab, e.Name(), ""); d != nil {
					extraDecls = append(extraDecls, extraDeclTask{srcIdx: i, decl: *d})
					repoSummaries[i].Manuscripts++
				}
			}
			if err := walkLeanFiles(i, src.Dir, src.Dir); err != nil {
				return nil, fmt.Errorf("walk %s: %w", src.Repo, err)
			}
		case "deepmind-era-papers":
			for _, bucket := range []string{"arxiv", "journals", "other"} {
				bDir := filepath.Join(src.Dir, bucket)
				entries, err := os.ReadDir(bDir)
				if err != nil {
					continue
				}
				for _, e := range entries {
					if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
						continue
					}
					pDir := filepath.Join(bDir, e.Name())
					if d := leanparse.ParseProjectReadme(pDir, filepath.Join(bucket, e.Name()), src.Repo, branch, src.Lab, e.Name(), ""); d != nil {
						extraDecls = append(extraDecls, extraDeclTask{srcIdx: i, decl: *d})
						repoSummaries[i].Manuscripts++
					}
				}
			}
			if err := walkLeanFiles(i, src.Dir, src.Dir); err != nil {
				return nil, fmt.Errorf("walk %s: %w", src.Repo, err)
			}
		default: // axiom-paper or generic Lean/TeX paper repo
			fallbackTitle := filepath.Base(src.Repo)
			if d := leanparse.ParseProjectReadme(src.Dir, "", src.Repo, branch, src.Lab, fallbackTitle, src.Description); d != nil {
				extraDecls = append(extraDecls, extraDeclTask{srcIdx: i, decl: *d})
				repoSummaries[i].Manuscripts++
			}
			if err := walkLeanFiles(i, src.Dir, src.Dir); err != nil {
				return nil, fmt.Errorf("walk %s: %w", src.Repo, err)
			}
		}
		// Optional activity JSONL (OpenGoat Desk open gaps, GitHub Discussions, GitHub Pull Requests).
		actPath := filepath.Join(src.Dir, ".pequalnp_activity.jsonl")
		if f, err := os.Open(actPath); err == nil {
			sc := bufio.NewScanner(f)
			sc.Buffer(make([]byte, 64<<10), 4<<20)
			actCount := 0
			for sc.Scan() {
				line := strings.TrimSpace(sc.Text())
				if line == "" {
					continue
				}
				var rec DeclRecord
				if err := json.Unmarshal([]byte(line), &rec); err != nil {
					continue
				}
				extraDecls = append(extraDecls, extraDeclTask{
					srcIdx: i,
					decl: leanparse.Decl{
						Name:    rec.Name,
						Short:   rec.Short,
						Kind:    rec.Kind,
						Area:    rec.Area,
						Subarea: rec.Subarea,
						Module:  rec.Module,
						File:    rec.File,
						Line:    rec.Line,
						Sig:     rec.Sig,
						Doc:     rec.Doc,
						Lab:     rec.Lab,
						Repo:    rec.Repo,
						URL:     rec.URL,
					},
				})
				actCount++
			}
			_ = f.Close()
			if actCount > 0 {
				fmt.Fprintf(os.Stderr, "[treedb-index] loaded %d activity items from %s\n", actCount, actPath)
			}
		}
	}
	sort.Slice(tasks, func(i, j int) bool {
		if tasks[i].srcIdx != tasks[j].srcIdx {
			return tasks[i].srcIdx < tasks[j].srcIdx
		}
		return tasks[i].relPath < tasks[j].relPath
	})

	workers := opts.Workers
	if workers <= 0 {
		workers = runtime.NumCPU()
		if workers < 1 {
			workers = 1
		}
	}

	db, err := OpenForBuild(opts.WorkDir)
	if err != nil {
		return nil, fmt.Errorf("open treedb for build: %w", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = db.Close()
		}
	}()

	tokPostings := make(map[string][]uint32, 16384)
	labPostings := make(map[string][]uint32, 8)
	areaPostings := make(map[string][]uint32, 64)
	subareaPostings := make(map[string][]uint32, 1024)
	kindPostings := make(map[string][]uint32, 16)
	modPostings := make(map[string][]uint32, len(tasks))
	var megaPostings []uint32
	var carrierPostings []uint32

	areaFiles := make(map[string]int, 64)
	areaMegaCount := make(map[string]int, 64)
	areaSubareas := make(map[string]map[string]struct{}, 64)
	subareaMegaCount := make(map[string]int, 1024)
	subareaPaperSets := make(map[string]map[string]struct{}, 1024)
	papers := make(map[string]*paperAccum, 4096)
	areaPaperStats := make(map[string]map[string]*areaPaperStat, 64)
	featuredByArea := make(map[string][]featuredCandidate, 64)

	const batchSize = 2048
	batch := db.NewBatch()
	inBatch := 0
	flushBatch := func() error {
		if inBatch == 0 {
			return nil
		}
		if err := batch.Write(); err != nil {
			return err
		}
		if err := batch.Close(); err != nil {
			return err
		}
		batch = db.NewBatch()
		inBatch = 0
		return nil
	}

	var nextID uint32
	annotatedCount := 0
	modRefsWritten := make(map[string]struct{}, len(tasks))

	const maxSemanticDocs = 32768
	var semFile *os.File
	var semWriter *bufio.Writer
	semWritten := 0
	if opts.SemanticDocsOut != "" {
		f, err := os.Create(opts.SemanticDocsOut)
		if err != nil {
			_ = batch.Close()
			return nil, fmt.Errorf("create semantic docs file: %w", err)
		}
		semFile = f
		semWriter = bufio.NewWriterSize(f, 256<<10)
		defer func() {
			if semWriter != nil {
				_ = semWriter.Flush()
			}
			if semFile != nil {
				_ = semFile.Close()
			}
		}()
	}
	emitSemanticDoc := func(rec *DeclRecord, priority bool) {
		if semWriter == nil || semWritten >= maxSemanticDocs {
			return
		}
		if !priority && semWritten >= maxSemanticDocs/2 {
			return
		}
		var sb strings.Builder
		sb.WriteString(rec.Short)
		if rec.Area != "" {
			sb.WriteByte(' ')
			sb.WriteString(rec.Area)
		}
		if rec.Doc != "" {
			sb.WriteByte(' ')
			sb.WriteString(rec.Doc)
		}
		if rec.Sig != "" && rec.Doc == "" {
			sb.WriteByte(' ')
			sb.WriteString(rec.Sig)
		}
		line, err := json.Marshal(SemanticDoc{ID: rec.ID, Text: sb.String()})
		if err == nil {
			_, _ = semWriter.Write(line)
			_ = semWriter.WriteByte('\n')
			semWritten++
		}
	}
	curBlock := make([]DeclRecord, 0, DeclBlockSize)
	var curBlockID uint32

	flushDeclBlock := func() error {
		if len(curBlock) == 0 {
			return nil
		}
		encoded, err := json.Marshal(curBlock)
		if err != nil {
			return fmt.Errorf("marshal decl block %d: %w", curBlockID, err)
		}
		if err := batch.Set(KeyDeclBlock(curBlockID), encoded); err != nil {
			return fmt.Errorf("set decl block %d: %w", curBlockID, err)
		}
		curBlock = curBlock[:0]
		curBlockID++
		inBatch++
		if inBatch >= batchSize {
			if err := flushBatch(); err != nil {
				return fmt.Errorf("flush decl block batch: %w", err)
			}
		}
		return nil
	}

	// Stream-parse files in bounded chunks to keep peak RAM low even on 85k+ files.
	const chunkSize = 256
	buildStart := time.Now()
	for chunkStart := 0; chunkStart < len(tasks); chunkStart += chunkSize {
		chunkEnd := min(chunkStart+chunkSize, len(tasks))
		chunkLen := chunkEnd - chunkStart
		results := make([]parsedFileResult, chunkLen)
		jobs := make(chan int, min(chunkLen, workers*4))
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for localIdx := range jobs {
					ft := tasks[chunkStart+localIdx]
					src := sources[ft.srcIdx]
					var srcAnn *leanparse.AnnotationIndex
					if src.Mode == "deepmind-paperlib" {
						srcAnn = ann
					}
					decls, parseErr := leanparse.ParseFile(ft.absPath, ft.relPath, tax, srcAnn)
					maxPerFile := src.MaxDeclsPerFile
					if maxPerFile == 0 {
						maxPerFile = opts.MaxDeclsPerFile
					}
					if parseErr == nil && maxPerFile > 0 {
						decls = selectFileDecls(decls, maxPerFile)
					}
					for di := range decls {
						if decls[di].Lab == "" {
							decls[di].Lab = src.Lab
						}
						if decls[di].Repo == "" {
							decls[di].Repo = src.Repo
						}
						if decls[di].URL == "" && src.Repo != "" {
							decls[di].URL = fmt.Sprintf("https://github.com/%s/blob/%s/%s#L%d", src.Repo, src.Branch, decls[di].File, decls[di].Line)
						}
						if src.Mode == "pequalnp" {
							// Extract area directly from lean/PEqualNP/<Track>/...
							trimmed := strings.TrimPrefix(decls[di].File, "lean/PEqualNP/")
							parts := strings.Split(trimmed, "/")
							if len(parts) >= 2 {
								decls[di].Area = parts[0]
								if parts[0] == "Outside" {
									base := strings.TrimSuffix(parts[len(parts)-1], ".lean")
									if segs := strings.Split(base, "_"); len(segs) >= 2 {
										decls[di].Subarea = strings.ToUpper(segs[1])
									}
								} else if len(parts) >= 3 {
									decls[di].Subarea = parts[1]
								} else {
									decls[di].Subarea = strings.TrimSuffix(parts[1], ".lean")
								}
							} else if strings.HasSuffix(trimmed, ".lean") {
								decls[di].Area = strings.TrimSuffix(trimmed, ".lean")
							}
						} else if decls[di].Area == "" || decls[di].Area == "Misc" || decls[di].Area == "lean" || decls[di].Area == "OAI" || decls[di].Area == "Papers" {
							decls[di].Area = leanparse.InferMathArea(decls[di].Name+" "+decls[di].File+" "+src.Description, decls[di].Doc)
						}
					}
					results[localIdx] = parsedFileResult{
						srcIdx:  ft.srcIdx,
						relPath: ft.relPath,
						decls:   decls,
						err:     parseErr,
					}
				}
			}()
		}
		for i := 0; i < chunkLen; i++ {
			jobs <- i
		}
		close(jobs)
		wg.Wait()

		for _, r := range results {
			if r.err != nil {
				_ = batch.Close()
				return nil, fmt.Errorf("parse %s: %w", r.relPath, r.err)
			}
			src := sources[r.srcIdx]
			modDeclIdx := 0
			var modRefs []leanparse.Ref
			modRefsChecked := false
			fileAreas := make(map[string]struct{}, 2)

			if len(r.decls) == 0 {
				if a, _ := tax.NormalizeAreaSubarea(r.relPath); a != "" {
					areaFiles[a]++
				}
			}

			for _, d := range r.decls {
				if !modRefsChecked && d.Module != "" && src.Mode == "deepmind-paperlib" && ann != nil {
					modRefsChecked = true
					modRefs = ann.LookupModule(d.Module)
					if len(modRefs) > 0 {
						if _, written := modRefsWritten[d.Module]; !written {
							modRefsWritten[d.Module] = struct{}{}
							encodedRefs, err := json.Marshal(modRefs)
							if err != nil {
								_ = batch.Close()
								return nil, fmt.Errorf("marshal modrefs %s: %w", d.Module, err)
							}
							if err := batch.Set(KeyModRefs(d.Module), encodedRefs); err != nil {
								_ = batch.Close()
								return nil, fmt.Errorf("set modrefs %s: %w", d.Module, err)
							}
							inBatch++
							if inBatch >= batchSize {
								if err := flushBatch(); err != nil {
									return nil, fmt.Errorf("flush modrefs batch: %w", err)
								}
							}
						}
					}
				}

				nextID++
				repoSummaries[r.srcIdx].Decls++
				rec := DeclRecord{
					ID:      nextID,
					Name:    d.Name,
					Short:   d.Short,
					Kind:    d.Kind,
					Area:    d.Area,
					Subarea: d.Subarea,
					Module:  d.Module,
					File:    d.File,
					Line:    d.Line,
					Sig:     d.Sig,
					Doc:     d.Doc,
					Mega:    d.Mega,
					Lab:     d.Lab,
					Repo:    d.Repo,
					URL:     d.URL,
					Refs:    d.Refs,
				}
				if rec.Lab != "" {
					labPostings[rec.Lab] = append(labPostings[rec.Lab], nextID)
				}
				emitSemanticDoc(&rec, rec.Mega || rec.Kind == "theorem")
				curBlock = append(curBlock, rec)
				if len(curBlock) == DeclBlockSize {
					if err := flushDeclBlock(); err != nil {
						_ = batch.Close()
						return nil, err
					}
				}

				if len(rec.Refs) > 0 || len(modRefs) > 0 {
					annotatedCount++
				}
				if rec.Area != "" {
					fileAreas[rec.Area] = struct{}{}
					areaPostings[rec.Area] = append(areaPostings[rec.Area], nextID)
					if rec.Mega {
						areaMegaCount[rec.Area]++
					}
					if rec.Subarea != "" {
						sk := rec.Area + "/" + rec.Subarea
						subareaPostings[sk] = append(subareaPostings[sk], nextID)
						if rec.Mega {
							subareaMegaCount[sk]++
						}
						subSet := areaSubareas[rec.Area]
						if subSet == nil {
							subSet = make(map[string]struct{}, 16)
							areaSubareas[rec.Area] = subSet
						}
						subSet[rec.Subarea] = struct{}{}
					}
				}
				if rec.Kind != "" {
					kindPostings[rec.Kind] = append(kindPostings[rec.Kind], nextID)
				}
				if rec.Module != "" {
					modPostings[rec.Module] = append(modPostings[rec.Module], nextID)
				}
				if rec.Mega {
					megaPostings = append(megaPostings, nextID)
				}
				isCarrier := leanparse.IsCarrierKind(rec.Kind)
				if isCarrier {
					carrierPostings = append(carrierPostings, nextID)
				}

				// Track deduplicated cited papers for this declaration.
				effRefs := rec.Refs
				if len(effRefs) == 0 {
					effRefs = modRefs
				}
				if len(effRefs) > 0 {
					var seenPaperIDs [leanparse.MaxRefsPerDecl]string
					seenCount := 0
					for _, ref := range effRefs {
						pid := PaperID(ref)
						if pid == "" {
							continue
						}
						dup := false
						for j := 0; j < seenCount; j++ {
							if seenPaperIDs[j] == pid {
								dup = true
								break
							}
						}
						if dup {
							continue
						}
						if seenCount < len(seenPaperIDs) {
							seenPaperIDs[seenCount] = pid
							seenCount++
						}

						pa := papers[pid]
						if pa == nil {
							pa = &paperAccum{
								id:         pid,
								title:      ref.Title,
								authors:    ref.Authors,
								year:       ref.Year,
								doi:        ref.DOI,
								url:        ref.URL,
								areaCounts: make(map[string]int, 2),
								subareaSet: make(map[string]struct{}, 4),
								moduleSet:  make(map[string]struct{}, 4),
							}
							papers[pid] = pa
						} else {
							if len(ref.Title) > len(pa.title) {
								pa.title = ref.Title
							}
							if pa.authors == "" && ref.Authors != "" {
								pa.authors = ref.Authors
							}
							if pa.year == 0 && ref.Year != 0 {
								pa.year = ref.Year
							}
							if pa.doi == "" && ref.DOI != "" {
								pa.doi = ref.DOI
							}
							if pa.url == "" && ref.URL != "" {
								pa.url = ref.URL
							}
						}

						pa.totalDecls++
						if rec.Mega {
							pa.megatheorems++
						}
						if len(pa.decls) < maxDeclsPerPaper {
							pa.decls = append(pa.decls, nextID)
						} else if rec.Mega && len(pa.extraMegas) < maxDeclsPerPaper {
							pa.extraMegas = append(pa.extraMegas, nextID)
						}

						if rec.Area != "" {
							pa.areaCounts[rec.Area]++
							aps := areaPaperStats[rec.Area]
							if aps == nil {
								aps = make(map[string]*areaPaperStat, 64)
								areaPaperStats[rec.Area] = aps
							}
							st := aps[pid]
							if st == nil {
								st = &areaPaperStat{}
								aps[pid] = st
							}
							st.decls++
							if rec.Mega {
								st.megas++
							}

							if rec.Subarea != "" {
								sk := rec.Area + "/" + rec.Subarea
								sps := subareaPaperSets[sk]
								if sps == nil {
									sps = make(map[string]struct{}, 16)
									subareaPaperSets[sk] = sps
								}
								sps[pid] = struct{}{}
								if _, exists := pa.subareaSet[rec.Subarea]; !exists && len(pa.subareas) < maxSubareasPerPaper {
									pa.subareaSet[rec.Subarea] = struct{}{}
									pa.subareas = append(pa.subareas, rec.Subarea)
								}
							}
						}
						if rec.Module != "" {
							if _, exists := pa.moduleSet[rec.Module]; !exists && len(pa.modules) < maxModulesPerPaper {
								pa.moduleSet[rec.Module] = struct{}{}
								pa.modules = append(pa.modules, rec.Module)
							}
						}
					}
				}

				// Track high-signal landmark megatheorems per area for Atlas.Featured.
				if rec.Mega {
					fScore := 0
					if rec.Doc != "" {
						fScore += 100
						if len(rec.Doc) >= 40 {
							fScore += 20
						}
					}
					if len(effRefs) > 0 {
						fScore += 100
					}
					if rec.Sig != "" {
						fScore += 10
					}
					featRec := rec
					if len(effRefs) > 0 {
						refsCopy := make([]leanparse.Ref, len(effRefs))
						copy(refsCopy, effRefs)
						populateRefPaperIDs(refsCopy)
						featRec.Refs = refsCopy
					}
					featuredByArea[rec.Area] = insertFeaturedCandidate(featuredByArea[rec.Area], featuredCandidate{
						rec:   featRec,
						score: fScore,
					})
				}

				// Index module-level citation tokens for carriers, megatheorems, and the
				// first 5 decls in the module so author/title searches find them without
				// bloating postings across every auxiliary lemma.
				var extraRefs []leanparse.Ref
				if len(rec.Refs) == 0 && len(modRefs) > 0 && (modDeclIdx < 5 || isCarrier || rec.Mega) {
					extraRefs = modRefs
				}
				for _, tok := range TokenizeDeclWithExtraRefs(&rec, extraRefs) {
					tokPostings[tok] = append(tokPostings[tok], nextID)
				}
				modDeclIdx++
			}
			for a := range fileAreas {
				areaFiles[a]++
			}
		}

		if chunkEnd%5000 < chunkSize || chunkEnd == len(tasks) {
			if len(tasks) >= 1000 {
				fmt.Fprintf(os.Stderr, "[treedb-index] parsed %d/%d files (%d decls, %d tokens) in %s\n",
					chunkEnd, len(tasks), nextID, len(tokPostings), time.Since(buildStart).Round(time.Millisecond))
			}
		}
	}

	// Ingest non-Lean manuscripts & project READMEs (OpenAI CONTENTS.md, Anthropic, Axiom, DeepMind era papers).
	for _, et := range extraDecls {
		d := et.decl
		nextID++
		repoSummaries[et.srcIdx].Decls++
		rec := DeclRecord{
			ID:      nextID,
			Name:    d.Name,
			Short:   d.Short,
			Kind:    d.Kind,
			Area:    d.Area,
			Subarea: d.Subarea,
			Module:  d.Module,
			File:    d.File,
			Line:    d.Line,
			Sig:     d.Sig,
			Doc:     d.Doc,
			Mega:    d.Mega,
			Lab:     d.Lab,
			Repo:    d.Repo,
			URL:     d.URL,
			Refs:    d.Refs,
		}
		curBlock = append(curBlock, rec)
		if len(curBlock) == DeclBlockSize {
			if err := flushDeclBlock(); err != nil {
				_ = batch.Close()
				return nil, err
			}
		}
		if len(rec.Refs) > 0 {
			annotatedCount++
		}
		if rec.Lab != "" {
			labPostings[rec.Lab] = append(labPostings[rec.Lab], nextID)
		}
		emitSemanticDoc(&rec, true)
		if rec.Area != "" {
			areaPostings[rec.Area] = append(areaPostings[rec.Area], nextID)
			areaFiles[rec.Area]++
			if rec.Subarea != "" {
				sk := rec.Area + "/" + rec.Subarea
				subareaPostings[sk] = append(subareaPostings[sk], nextID)
				if areaSubareas[rec.Area] == nil {
					areaSubareas[rec.Area] = make(map[string]struct{}, 8)
				}
				areaSubareas[rec.Area][rec.Subarea] = struct{}{}
			}
		}
		if rec.Kind != "" {
			kindPostings[rec.Kind] = append(kindPostings[rec.Kind], nextID)
		}
		for _, tok := range TokenizeDeclWithExtraRefs(&rec, nil) {
			tokPostings[tok] = append(tokPostings[tok], nextID)
		}
	}
	if err := flushDeclBlock(); err != nil {
		_ = batch.Close()
		return nil, err
	}
	if err := flushBatch(); err != nil {
		return nil, fmt.Errorf("flush final decl batch: %w", err)
	}
	if err := db.Checkpoint(); err != nil {
		_ = batch.Close()
		return nil, fmt.Errorf("checkpoint after decls: %w", err)
	}

	writePostingMap := func(prefixFn func(string) []byte, m map[string][]uint32) error {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if err := batch.Set(prefixFn(k), EncodePostings(m[k])); err != nil {
				return err
			}
			inBatch++
			if inBatch >= batchSize {
				if err := flushBatch(); err != nil {
					return err
				}
			}
		}
		return nil
	}

	if err := writePostingMap(KeyTok, tokPostings); err != nil {
		_ = batch.Close()
		return nil, fmt.Errorf("write tok postings: %w", err)
	}
	if err := writePostingMap(KeyLab, labPostings); err != nil {
		_ = batch.Close()
		return nil, fmt.Errorf("write lab postings: %w", err)
	}
	if err := writePostingMap(KeyArea, areaPostings); err != nil {
		_ = batch.Close()
		return nil, fmt.Errorf("write area postings: %w", err)
	}
	if err := writePostingMap(func(k string) []byte { return []byte("subarea:" + k) }, subareaPostings); err != nil {
		_ = batch.Close()
		return nil, fmt.Errorf("write subarea postings: %w", err)
	}
	if err := writePostingMap(KeyKind, kindPostings); err != nil {
		_ = batch.Close()
		return nil, fmt.Errorf("write kind postings: %w", err)
	}
	if err := writePostingMap(KeyMod, modPostings); err != nil {
		_ = batch.Close()
		return nil, fmt.Errorf("write mod postings: %w", err)
	}
	if len(megaPostings) > 0 {
		if err := batch.Set(KeyMegaAll, EncodePostings(megaPostings)); err != nil {
			_ = batch.Close()
			return nil, fmt.Errorf("write mega postings: %w", err)
		}
		inBatch++
	}
	if len(carrierPostings) > 0 {
		if err := batch.Set(KeyCarrierAll, EncodePostings(carrierPostings)); err != nil {
			_ = batch.Close()
			return nil, fmt.Errorf("write carrier postings: %w", err)
		}
		inBatch++
	}

	// Write area_papers:<Area> (top 150 per area) and collect the deduplicated set
	// of selected papers so paper_meta/paper_decls stay compact.
	selectedPapers := make(map[string]struct{}, len(areaPaperStats)*maxPapersPerArea)
	areaNames := make([]string, 0, len(areaPostings))
	for a := range areaPostings {
		areaNames = append(areaNames, a)
	}
	sort.Strings(areaNames)
	for _, area := range areaNames {
		aps := areaPaperStats[area]
		if len(aps) == 0 {
			continue
		}
		type rankedPaper struct {
			summary PaperSummary
			score   int
		}
		list := make([]rankedPaper, 0, len(aps))
		for pid, st := range aps {
			pa := papers[pid]
			if pa == nil {
				continue
			}
			list = append(list, rankedPaper{
				summary: pa.summary(area, st.decls, st.megas),
				score:   st.megas*3 + st.decls,
			})
		}
		sort.Slice(list, func(i, j int) bool {
			if list[i].score != list[j].score {
				return list[i].score > list[j].score
			}
			if list[i].summary.Title != list[j].summary.Title {
				return list[i].summary.Title < list[j].summary.Title
			}
			return list[i].summary.ID < list[j].summary.ID
		})
		if len(list) > maxPapersPerArea {
			list = list[:maxPapersPerArea]
		}
		topPapers := make([]PaperSummary, len(list))
		for i, rp := range list {
			topPapers[i] = rp.summary
			selectedPapers[rp.summary.ID] = struct{}{}
		}
		rawPapers, err := json.Marshal(topPapers)
		if err != nil {
			_ = batch.Close()
			return nil, fmt.Errorf("marshal area_papers %s: %w", area, err)
		}
		if err := batch.Set(KeyAreaPapers(area), rawPapers); err != nil {
			_ = batch.Close()
			return nil, fmt.Errorf("write area_papers %s: %w", area, err)
		}
		inBatch++
		if inBatch >= batchSize {
			if err := flushBatch(); err != nil {
				return nil, fmt.Errorf("flush area_papers batch: %w", err)
			}
		}
	}

	// Write paper_meta:<id> and paper_decls:<id> ONLY for papers selected into at
	// least one area_papers:<Area>.
	selectedPaperIDs := make([]string, 0, len(selectedPapers))
	for pid := range selectedPapers {
		selectedPaperIDs = append(selectedPaperIDs, pid)
	}
	sort.Strings(selectedPaperIDs)
	for _, pid := range selectedPaperIDs {
		pa := papers[pid]
		if pa == nil {
			continue
		}
		metaBytes, err := json.Marshal(pa.summary("", -1, -1))
		if err != nil {
			_ = batch.Close()
			return nil, fmt.Errorf("marshal paper_meta %s: %w", pid, err)
		}
		if err := batch.Set(KeyPaperMeta(pid), metaBytes); err != nil {
			_ = batch.Close()
			return nil, fmt.Errorf("write paper_meta %s: %w", pid, err)
		}
		inBatch++
		if err := batch.Set(KeyPaperDecls(pid), EncodePostings(pa.finalDeclIDs())); err != nil {
			_ = batch.Close()
			return nil, fmt.Errorf("write paper_decls %s: %w", pid, err)
		}
		inBatch++
		if inBatch >= batchSize {
			if err := flushBatch(); err != nil {
				return nil, fmt.Errorf("flush paper batch: %w", err)
			}
		}
	}

	// Build meta:atlas with area summaries, top 40 subareas per area, and up to
	// 12 diverse featured megatheorems.
	areas := sortedFacets(areaPostings)
	kinds := sortedFacets(kindPostings)

	atlasAreas := make([]AreaAtlasEntry, 0, len(areas))
	for _, af := range areas {
		subSet := areaSubareas[af.Name]
		subs := make([]SubareaSummary, 0, len(subSet))
		for sub := range subSet {
			sk := af.Name + "/" + sub
			subs = append(subs, SubareaSummary{
				Name:         sub,
				Decls:        len(subareaPostings[sk]),
				Megatheorems: subareaMegaCount[sk],
				Papers:       len(subareaPaperSets[sk]),
			})
		}
		sort.Slice(subs, func(i, j int) bool {
			if subs[i].Decls != subs[j].Decls {
				return subs[i].Decls > subs[j].Decls
			}
			return subs[i].Name < subs[j].Name
		})
		if len(subs) > maxSubareasPerArea {
			subs = subs[:maxSubareasPerArea]
		}
		atlasAreas = append(atlasAreas, AreaAtlasEntry{
			Name:         af.Name,
			Description:  tax.AreaDescription(af.Name),
			Decls:        af.Count,
			Files:        areaFiles[af.Name],
			Megatheorems: areaMegaCount[af.Name],
			Papers:       len(areaPaperStats[af.Name]),
			Subareas:     subs,
		})
	}

	featured := make([]DeclRecord, 0, maxFeaturedMegas)
	featuredSeen := make(map[uint32]struct{}, maxFeaturedMegas)
	// Pass 1: pick at most 1 top-scoring megatheorem per area for diversity.
	for _, ae := range atlasAreas {
		if len(featured) >= maxFeaturedMegas {
			break
		}
		cands := featuredByArea[ae.Name]
		if len(cands) == 0 {
			continue
		}
		featured = append(featured, cands[0].rec)
		featuredSeen[cands[0].rec.ID] = struct{}{}
	}
	// Pass 2: if fewer than maxFeaturedMegas areas had megatheorems, fill remaining
	// slots from remaining candidates sorted by score desc, then ID asc.
	if len(featured) < maxFeaturedMegas {
		var extras []featuredCandidate
		for _, cands := range featuredByArea {
			for _, c := range cands {
				if _, used := featuredSeen[c.rec.ID]; !used {
					extras = append(extras, c)
				}
			}
		}
		sort.Slice(extras, func(i, j int) bool {
			if extras[i].score != extras[j].score {
				return extras[i].score > extras[j].score
			}
			return extras[i].rec.ID < extras[j].rec.ID
		})
		for _, c := range extras {
			if len(featured) >= maxFeaturedMegas {
				break
			}
			featured = append(featured, c.rec)
			featuredSeen[c.rec.ID] = struct{}{}
		}
	}

	atlasBytes, err := json.Marshal(&AtlasData{
		Areas:    atlasAreas,
		Featured: featured,
	})
	if err != nil {
		_ = batch.Close()
		return nil, fmt.Errorf("marshal atlas: %w", err)
	}
	if err := batch.Set(KeyAtlas, atlasBytes); err != nil {
		_ = batch.Close()
		return nil, fmt.Errorf("write atlas: %w", err)
	}
	inBatch++

	manifest := &Manifest{
		SchemaVersion:    SchemaVersion,
		CommitSHA:        opts.CommitSHA,
		BuiltAt:          time.Now().UTC().Format(time.RFC3339),
		TotalFiles:       len(tasks),
		TotalDecls:       int(nextID),
		MegatheoremCount: len(megaPostings),
		AnnotatedCount:   annotatedCount,
		Labs:             sortedFacets(labPostings),
		Repos:            repoSummaries,
		Areas:            areas,
		Kinds:            kinds,
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		_ = batch.Close()
		return nil, fmt.Errorf("marshal manifest: %w", err)
	}
	if err := batch.Set(KeyManifest, manifestBytes); err != nil {
		_ = batch.Close()
		return nil, fmt.Errorf("write manifest: %w", err)
	}
	inBatch++
	if err := flushBatch(); err != nil {
		return nil, fmt.Errorf("flush postings batch: %w", err)
	}
	if err := batch.Close(); err != nil {
		return nil, fmt.Errorf("close batch: %w", err)
	}

	if err := db.Checkpoint(); err != nil {
		return nil, fmt.Errorf("final checkpoint: %w", err)
	}
	if err := db.Close(); err != nil {
		return nil, fmt.Errorf("close db: %w", err)
	}
	closed = true
	return manifest, nil
}

func sortedFacets(m map[string][]uint32) []FacetCount {
	out := make([]FacetCount, 0, len(m))
	for k, v := range m {
		out = append(out, FacetCount{Name: k, Count: len(v)})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// Keep a compile-time reference to treedb.DB for clarity.
var _ *treedb.DB
