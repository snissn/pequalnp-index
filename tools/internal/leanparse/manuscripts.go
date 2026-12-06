//go:build !(js && wasm)

package leanparse

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	reFamilyHeading = regexp.MustCompile(`\*\*(\d+\.\s+[^*]+)\*\*\s*(.*)`)
	rePaperLink     = regexp.MustCompile(`\[([^\]]+)\]\((preprints/[^)]+\.pdf)\)`)
	reHTMLTag       = regexp.MustCompile(`<[^>]+>`)
	reGitHubMath    = regexp.MustCompile("\\$`([^`]+)`\\$")
	reMultiSpace    = regexp.MustCompile(`\s+`)
)

func cleanHTMLAndMath(s string) string {
	// Convert GitHub Markdown $`...`$ inline math into standard $...$ so our frontend math renderer typesets it cleanly.
	s = reGitHubMath.ReplaceAllString(s, `$$$1$$`)
	s = strings.ReplaceAll(s, "&emsp;", " ")
	s = strings.ReplaceAll(s, "&nbsp;", " ")
	s = strings.ReplaceAll(s, "&amp;", "&")
	s = strings.ReplaceAll(s, "&lt;", "<")
	s = strings.ReplaceAll(s, "&gt;", ">")
	s = reHTMLTag.ReplaceAllString(s, "")
	s = reMultiSpace.ReplaceAllString(strings.TrimSpace(s), " ")
	return s
}

// InferMathArea maps a manuscript title/abstract to a canonical mathematical area.
func InferMathArea(title, abstract string) string {
	s := strings.ToLower(title + " " + abstract)
	switch {
	case strings.Contains(s, "elliptic curve") || strings.Contains(s, "selmer") || strings.Contains(s, "birch") ||
		strings.Contains(s, "zeta") || strings.Contains(s, "riemann") || strings.Contains(s, "prime") ||
		strings.Contains(s, "diophantine") || strings.Contains(s, "modular form") || strings.Contains(s, "cusp form") ||
		strings.Contains(s, "number field") || strings.Contains(s, "galois") || strings.Contains(s, "partition") ||
		strings.Contains(s, "ramanujan") || strings.Contains(s, "collatz") || strings.Contains(s, "q-series"):
		return "NumberTheory"
	case strings.Contains(s, "abelian variet") || strings.Contains(s, "hodge") || strings.Contains(s, "algebraic cycle") ||
		strings.Contains(s, "cohomology") || strings.Contains(s, "sheaf") || strings.Contains(s, "stacks") ||
		strings.Contains(s, "mordell") || strings.Contains(s, "minimal model") || strings.Contains(s, "scheme") ||
		strings.Contains(s, "kuga-satake") || strings.Contains(s, "weil conjecture"):
		return "AlgebraicGeometry"
	case strings.Contains(s, "4-sphere") || strings.Contains(s, "poincar") || strings.Contains(s, "knot") ||
		strings.Contains(s, "homotopy") || strings.Contains(s, "manifold") || strings.Contains(s, "topology") ||
		strings.Contains(s, "cobordism"):
		return "Topology"
	case strings.Contains(s, "simple group") || strings.Contains(s, "group ring") || strings.Contains(s, "cohen-macaulay") ||
		strings.Contains(s, "division ring") || strings.Contains(s, "semigroup") || strings.Contains(s, "cluster algebra") ||
		strings.Contains(s, "symmetric group") || strings.Contains(s, "lie ") || strings.Contains(s, "polynomial") ||
		strings.Contains(s, "syzygy") || strings.Contains(s, "syzigy"):
		return "Algebra"
	case strings.Contains(s, "complexity") || strings.Contains(s, "3sum") || strings.Contains(s, "apsp") ||
		strings.Contains(s, "exponential time") || strings.Contains(s, "vp") || strings.Contains(s, "quantum algorithm") ||
		strings.Contains(s, "lattice problem") || strings.Contains(s, "cryptograph"):
		return "ComputerScience"
	case strings.Contains(s, "matroid") || strings.Contains(s, "ramsey") || strings.Contains(s, "combinator") ||
		strings.Contains(s, "permutation") || strings.Contains(s, "dyck") || strings.Contains(s, "graph") ||
		strings.Contains(s, "hypergraph") || strings.Contains(s, "covering conjecture"):
		return "Combinatorics"
	case strings.Contains(s, "probability") || strings.Contains(s, "random") || strings.Contains(s, "potts") ||
		strings.Contains(s, "shuffle") || strings.Contains(s, "cutoff") || strings.Contains(s, "band matrix") ||
		strings.Contains(s, "ergodic") || strings.Contains(s, "markov"):
		return "Probability"
	case strings.Contains(s, "spacetime") || strings.Contains(s, "penrose") || strings.Contains(s, "quantum") ||
		strings.Contains(s, "area law") || strings.Contains(s, "kohn-sham") || strings.Contains(s, "coulomb") ||
		strings.Contains(s, "spectral gap"):
		return "MathematicalPhysics"
	case strings.Contains(s, "varifold") || strings.Contains(s, "curvature") || strings.Contains(s, "yamabe") ||
		strings.Contains(s, "lattice triangle") || strings.Contains(s, "differential") || strings.Contains(s, "metric"):
		return "Geometry"
	case strings.Contains(s, "hilbert space") || strings.Contains(s, "invariant subspace") || strings.Contains(s, "banach") ||
		strings.Contains(s, "fourier") || strings.Contains(s, "pde") || strings.Contains(s, "entropy"):
		return "Analysis"
	case strings.Contains(s, "categoricity") || strings.Contains(s, "forcing") || strings.Contains(s, "model theory") ||
		strings.Contains(s, "aumann") || strings.Contains(s, "logic"):
		return "Logic"
	default:
		return "Mathematics"
	}
}

// ParseOpenAIContents parses openai/math/CONTENTS.md into searchable manuscript records.
func ParseOpenAIContents(contentsPath, repoSlug, branch string) ([]Decl, error) {
	raw, err := os.ReadFile(contentsPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if branch == "" {
		branch = "main"
	}
	blocks := strings.Split(string(raw), "<tbody>")
	var out []Decl
	currentFamily := ""

	for _, blk := range blocks {
		if m := reFamilyHeading.FindStringSubmatch(blk); m != nil {
			currentFamily = cleanHTMLAndMath(m[1])
			continue
		}
		pm := rePaperLink.FindStringSubmatch(blk)
		if pm == nil {
			continue
		}
		title := cleanHTMLAndMath(pm[1])
		pdfRel := strings.TrimSpace(pm[2])
		// Extract abstract text following the link line inside this <td> block.
		idx := strings.Index(blk, pm[0])
		rest := ""
		if idx >= 0 {
			rest = blk[idx+len(pm[0]):]
		}
		if endTD := strings.Index(rest, "</td>"); endTD >= 0 {
			rest = rest[:endTD]
		}
		abstract := cleanHTMLAndMath(rest)
		if len(abstract) > 360 {
			abstract = abstract[:357] + "..."
		}
		area := InferMathArea(title, abstract)
		subarea := "OpenAI Preprints"
		if currentFamily != "" {
			subarea = currentFamily
			if len(subarea) > 60 {
				subarea = subarea[:57] + "..."
			}
		}
		pdfURL := fmt.Sprintf("https://github.com/%s/blob/%s/%s", repoSlug, branch, pdfRel)
		out = append(out, Decl{
			Name:    title,
			Short:   title,
			Kind:    "manuscript",
			Area:    area,
			Subarea: subarea,
			Module:  filepath.Dir(pdfRel),
			File:    pdfRel,
			Line:    1,
			Doc:     abstract,
			Lab:     "OpenAI",
			Repo:    repoSlug,
			URL:     pdfURL,
			Refs: []Ref{{
				Title:   title,
				Authors: "OpenAI",
				Year:    2026,
				URL:     pdfURL,
			}},
		})
	}
	return out, nil
}

// ParseProjectReadme extracts a manuscript/overview Decl from a project README.md
// (used for anthropics/formal-math subdirectories and AxiomMath repositories).
func ParseProjectReadme(dir, relPrefix, repoSlug, branch, lab, fallbackTitle, repoDesc string) *Decl {
	if branch == "" {
		branch = "main"
	}
	readmePath := filepath.Join(dir, "README.md")
	raw, err := os.ReadFile(readmePath)
	title := strings.TrimSpace(fallbackTitle)
	abstract := strings.TrimSpace(repoDesc)

	if err == nil && len(raw) > 0 {
		lines := strings.Split(string(raw), "\n")
		var para []string
		for _, line := range lines {
			t := strings.TrimSpace(line)
			if t == "" {
				if len(para) > 0 {
					break
				}
				continue
			}
			if strings.HasPrefix(t, "# ") && (title == "" || title == fallbackTitle) {
				cand := strings.TrimSpace(strings.TrimPrefix(t, "# "))
				if cand != "" {
					title = cleanHTMLAndMath(cand)
				}
				continue
			}
			if strings.HasPrefix(t, "#") || strings.HasPrefix(t, "```") || strings.HasPrefix(t, "![") || strings.HasPrefix(t, "[![") {
				if len(para) > 0 {
					break
				}
				continue
			}
			para = append(para, t)
			if len(strings.Join(para, " ")) > 260 {
				break
			}
		}
		if len(para) > 0 {
			abstract = cleanHTMLAndMath(strings.Join(para, " "))
		}
	}
	if title == "" {
		return nil
	}
	if len(abstract) > 340 {
		abstract = abstract[:337] + "..."
	}

	// Check if there's a PDF in this project dir (e.g., AxiomMath/erh-preprint).
	targetRel := filepath.ToSlash(filepath.Join(relPrefix, "README.md"))
	if entries, rerr := os.ReadDir(dir); rerr == nil {
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".pdf") {
				targetRel = filepath.ToSlash(filepath.Join(relPrefix, e.Name()))
				break
			}
		}
	}
	targetRel = strings.TrimPrefix(targetRel, "./")
	url := fmt.Sprintf("https://github.com/%s/blob/%s/%s", repoSlug, branch, targetRel)
	area := InferMathArea(title, abstract)

	return &Decl{
		Name:    title,
		Short:   title,
		Kind:    "manuscript",
		Area:    area,
		Subarea: lab,
		Module:  repoSlug,
		File:    targetRel,
		Line:    1,
		Doc:     abstract,
		Lab:     lab,
		Repo:    repoSlug,
		URL:     url,
		Refs: []Ref{{
			Title:   title,
			Authors: lab,
			Year:    2026,
			URL:     url,
		}},
	}
}
