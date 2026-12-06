package leanparse

import (
	"bufio"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const (
	MaxRefsPerDecl = 3
	MaxTitleBytes  = 140
)

// Ref is a compact bibliographic reference attached to a declaration or module.
type Ref struct {
	PaperID string `json:"paper_id,omitempty"`
	Title   string `json:"title,omitempty"`
	Authors string `json:"authors,omitempty"`
	Year    int    `json:"year,omitempty"`
	DOI     string `json:"doi,omitempty"`
	URL     string `json:"url,omitempty"`
}

// AnnotationIndex maps module and declaration keys to compact literature citations.
type AnnotationIndex struct {
	byDecl   map[string][]Ref
	byModule map[string][]Ref
}

type annotationRecord struct {
	Object []struct {
		Location struct {
			Module      string `json:"module"`
			Declaration string `json:"declaration"`
		} `json:"location"`
	} `json:"object"`
	Subject []struct {
		URI      string `json:"uri"`
		Citation struct {
			Title  string `json:"title"`
			DOI    string `json:"DOI"`
			Author []struct {
				Family  string `json:"family"`
				Given   string `json:"given"`
				Literal string `json:"literal"`
			} `json:"author"`
			Issued struct {
				DateParts [][]any `json:"date-parts"`
			} `json:"issued"`
		} `json:"citation"`
	} `json:"subject"`
	Note string `json:"note"`
}

// LoadAnnotations walks annotations/PaperLib/**/*.jsonl under repoRoot and
// indexes up to MaxRefsPerDecl compact references per declaration and per module.
func LoadAnnotations(repoRoot string) (*AnnotationIndex, error) {
	idx := &AnnotationIndex{
		byDecl:   make(map[string][]Ref),
		byModule: make(map[string][]Ref),
	}
	root := filepath.Join(repoRoot, "annotations", "PaperLib")
	if _, err := os.Stat(root); err != nil {
		if os.IsNotExist(err) {
			return idx, nil
		}
		return nil, err
	}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}
		return idx.loadFile(path)
	})
	if err != nil {
		return nil, err
	}
	return idx, nil
}

func (idx *AnnotationIndex) loadFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	// Some annotation lines list dozens of declarations in one object array.
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec annotationRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			// Skip malformed lines gracefully rather than aborting the whole index.
			continue
		}
		refs := extractRefs(&rec)
		if len(refs) == 0 {
			continue
		}
		for _, obj := range rec.Object {
			mod := strings.TrimSpace(obj.Location.Module)
			if mod == "" {
				continue
			}
			decl := strings.TrimSpace(obj.Location.Declaration)
			if decl == "" {
				idx.byModule[mod] = mergeRefs(idx.byModule[mod], refs, MaxRefsPerDecl)
			} else {
				key := mod + "::" + decl
				idx.byDecl[key] = mergeRefs(idx.byDecl[key], refs, MaxRefsPerDecl)
			}
		}
	}
	return sc.Err()
}

func extractRefs(rec *annotationRecord) []Ref {
	out := make([]Ref, 0, min(len(rec.Subject), MaxRefsPerDecl))
	for _, s := range rec.Subject {
		title := truncateUTF8(collapseWS(s.Citation.Title), MaxTitleBytes)
		doi := strings.TrimSpace(s.Citation.DOI)
		url := strings.TrimSpace(s.URI)
		if title == "" && doi == "" && url == "" {
			continue
		}
		var families []string
		for _, a := range s.Citation.Author {
			name := strings.TrimSpace(a.Family)
			if name == "" {
				name = strings.TrimSpace(a.Literal)
			}
			if name != "" {
				families = append(families, name)
			}
		}
		authors := ""
		if len(families) > 3 {
			authors = strings.Join(families[:3], ", ") + " et al."
		} else if len(families) > 0 {
			authors = strings.Join(families, ", ")
		}
		year := 0
		if len(s.Citation.Issued.DateParts) > 0 && len(s.Citation.Issued.DateParts[0]) > 0 {
			switch v := s.Citation.Issued.DateParts[0][0].(type) {
			case float64:
				year = int(v)
			case int:
				year = v
			}
		}
		ref := Ref{
			Title:   title,
			Authors: authors,
			Year:    year,
			DOI:     doi,
			URL:     url,
		}
		out = mergeRefs(out, []Ref{ref}, MaxRefsPerDecl)
		if len(out) >= MaxRefsPerDecl {
			break
		}
	}
	return out
}

func refKey(r Ref) string {
	if r.DOI != "" {
		return "doi:" + strings.ToLower(r.DOI)
	}
	if r.URL != "" {
		return "url:" + strings.ToLower(r.URL)
	}
	return "title:" + strings.ToLower(r.Title)
}

func mergeRefs(dst, src []Ref, limit int) []Ref {
	if len(dst) >= limit {
		return dst
	}
	seen := make(map[string]struct{}, len(dst))
	for _, r := range dst {
		seen[refKey(r)] = struct{}{}
	}
	for _, r := range src {
		if len(dst) >= limit {
			break
		}
		k := refKey(r)
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		dst = append(dst, r)
	}
	return dst
}

// LookupDeclOnly returns up to MaxRefsPerDecl references that explicitly name
// the declaration (without falling back to module-level references).
func (idx *AnnotationIndex) LookupDeclOnly(module, fullName, shortName string) []Ref {
	if idx == nil {
		return nil
	}
	var out []Ref
	if refs, ok := idx.byDecl[module+"::"+fullName]; ok {
		out = mergeRefs(out, refs, MaxRefsPerDecl)
	}
	if stripped := strings.TrimPrefix(fullName, "PaperLib."); stripped != fullName {
		if refs, ok := idx.byDecl[module+"::"+stripped]; ok {
			out = mergeRefs(out, refs, MaxRefsPerDecl)
		}
	}
	if shortName != "" && shortName != fullName {
		if refs, ok := idx.byDecl[module+"::"+shortName]; ok {
			out = mergeRefs(out, refs, MaxRefsPerDecl)
		}
	}
	return out
}

// LookupModule returns up to MaxRefsPerDecl module-level references for module.
func (idx *AnnotationIndex) LookupModule(module string) []Ref {
	if idx == nil {
		return nil
	}
	refs, ok := idx.byModule[module]
	if !ok || len(refs) == 0 {
		return nil
	}
	out := make([]Ref, len(refs))
	copy(out, refs)
	return out
}

// Lookup returns up to MaxRefsPerDecl references matching the declaration
// (trying exact full name, PaperLib-stripped name, short name, and falling back
// to module-level references).
func (idx *AnnotationIndex) Lookup(module, fullName, shortName string) []Ref {
	out := idx.LookupDeclOnly(module, fullName, shortName)
	if len(out) == 0 {
		out = idx.LookupModule(module)
	}
	return out
}
