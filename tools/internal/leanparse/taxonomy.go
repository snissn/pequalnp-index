package leanparse

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// Taxonomy normalizes PaperLib L1/L2 (area/subarea) paths using
// scripts/canonical_l2_taxonomy.json when available.
type Taxonomy struct {
	canonicalAreas    map[string]bool
	areaDescriptions  map[string]string
	legacyL2Redirects map[string][2]string
}

type taxonomyFile struct {
	Areas map[string]struct {
		Description string `json:"description"`
	} `json:"areas"`
	LegacyL2Redirects map[string]struct {
		Target string `json:"target"`
	} `json:"legacy_l2_redirects"`
}

// LoadTaxonomy loads scripts/canonical_l2_taxonomy.json from repoRoot if present.
// Missing taxonomy files return an empty Taxonomy without error so fallback
// path-based extraction still works.
func LoadTaxonomy(repoRoot string) (*Taxonomy, error) {
	t := &Taxonomy{
		canonicalAreas:    make(map[string]bool),
		areaDescriptions:  make(map[string]string),
		legacyL2Redirects: make(map[string][2]string),
	}
	path := filepath.Join(repoRoot, "scripts", "canonical_l2_taxonomy.json")
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return t, nil
		}
		return nil, err
	}
	var tf taxonomyFile
	if err := json.Unmarshal(data, &tf); err != nil {
		return nil, err
	}
	for area, info := range tf.Areas {
		t.canonicalAreas[area] = true
		if desc := strings.TrimSpace(info.Description); desc != "" {
			t.areaDescriptions[area] = desc
		}
	}
	for src, redir := range tf.LegacyL2Redirects {
		target := strings.TrimSpace(redir.Target)
		if target == "" || strings.Contains(target, "{") {
			continue
		}
		parts := strings.Split(target, "/")
		if len(parts) >= 2 && parts[0] != "" && parts[1] != "" {
			t.legacyL2Redirects[src] = [2]string{parts[0], parts[1]}
		}
	}
	return t, nil
}

// NormalizeAreaSubarea derives canonical (area, subarea) from a PaperLib
// slash-separated relative path (e.g. "PaperLib/Algebra/Lie/Bialgebra.lean").
func (t *Taxonomy) NormalizeAreaSubarea(relSlashPath string) (area, subarea string) {
	trimmed := strings.TrimPrefix(relSlashPath, "PaperLib/")
	trimmed = strings.TrimSuffix(trimmed, ".lean")
	parts := strings.Split(trimmed, "/")
	if len(parts) == 0 {
		return "Other", ""
	}
	area = parts[0]
	if len(parts) >= 2 {
		subarea = parts[1]
	}
	if t != nil && area != "" && subarea != "" {
		if redir, ok := t.legacyL2Redirects[area+"/"+subarea]; ok {
			area = redir[0]
			subarea = redir[1]
		}
	}
	return area, subarea
}

// AreaDescription returns the canonical description string for area from
// scripts/canonical_l2_taxonomy.json, or "" if unavailable.
func (t *Taxonomy) AreaDescription(area string) string {
	if t == nil {
		return ""
	}
	return t.areaDescriptions[area]
}
