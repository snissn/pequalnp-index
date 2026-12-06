package leanparse

import (
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	MaxSigBytes = 220
	MaxDocBytes = 200
)

// Decl represents a single parsed public Lean 4 declaration.
type Decl struct {
	Name    string `json:"name"`
	Short   string `json:"short"`
	Kind    string `json:"kind"`
	Area    string `json:"area"`
	Subarea string `json:"subarea"`
	Module  string `json:"module"`
	File    string `json:"file"`
	Line    int    `json:"line"`
	Sig     string `json:"sig,omitempty"`
	Doc     string `json:"doc,omitempty"`
	Mega    bool   `json:"mega,omitempty"`
	Lab     string `json:"lab,omitempty"`
	Repo    string `json:"repo,omitempty"`
	URL     string `json:"url,omitempty"`
	Refs    []Ref  `json:"refs,omitempty"`
}

// IsCarrierKind reports whether kind is a carrier/type/definition kind.
func IsCarrierKind(kind string) bool {
	switch kind {
	case "structure", "class", "inductive", "def", "abbrev":
		return true
	default:
		return false
	}
}

type scopeEntry struct {
	isNamespace bool
	parts       []string
	name        string
}

var declKinds = map[string]bool{
	"theorem":     true,
	"lemma":       true,
	"def":         true,
	"abbrev":      true,
	"structure":   true,
	"class":       true,
	"inductive":   true,
	"axiom":       true,
	"megatheorem": true,
}

var modifiers = map[string]bool{
	"private":       true,
	"protected":     true,
	"noncomputable": true,
	"unsafe":        true,
	"partial":       true,
	"scoped":        true,
	"local":         true,
	"public":        true,
	"meta":          true,
}

// ParseFile reads and parses a single Lean 4 file.
// relPath should be relative to repoRoot (e.g. "PaperLib/Algebra/Lie/Bialgebra.lean").
func ParseFile(absPath, relPath string, tax *Taxonomy, ann *AnnotationIndex) ([]Decl, error) {
	data, err := os.ReadFile(absPath)
	if err != nil {
		return nil, err
	}
	return ParseSource(string(data), relPath, tax, ann), nil
}

// ParseSource parses Lean 4 source text without regexes.
func ParseSource(src, relPath string, tax *Taxonomy, ann *AnnotationIndex) []Decl {
	relSlash := filepath.ToSlash(relPath)
	module := strings.TrimSuffix(relSlash, ".lean")
	module = strings.ReplaceAll(module, "/", ".")
	area, subarea := "", ""
	if tax != nil {
		area, subarea = tax.NormalizeAreaSubarea(relSlash)
	} else {
		area, subarea = (*Taxonomy)(nil).NormalizeAreaSubarea(relSlash)
	}

	lines := strings.Split(src, "\n")
	var (
		decls       []Decl
		scopes      []scopeEntry
		pendingDoc  string
		pendingAttr []string
		blockDepth  int
		inDocBlock  bool
		inModBlock  bool
		docBuf      strings.Builder
		attrOpen    bool
		attrBuf     strings.Builder
	)

	for i := 0; i < len(lines); i++ {
		line := strings.TrimRight(lines[i], "\r")
		trimmed := strings.TrimSpace(line)

		// Handle ongoing block comment / docstring.
		if blockDepth > 0 {
			endIdx, newDepth := scanBlockComment(line, blockDepth)
			if inDocBlock {
				if newDepth == 0 {
					docBuf.WriteByte(' ')
					docBuf.WriteString(line[:endIdx])
					pendingDoc = truncateUTF8(collapseWS(docBuf.String()), MaxDocBytes)
					docBuf.Reset()
					inDocBlock = false
				} else {
					docBuf.WriteByte(' ')
					docBuf.WriteString(line)
				}
			} else if inModBlock && newDepth == 0 {
				inModBlock = false
			}
			blockDepth = newDepth
			continue
		}

		// Handle ongoing multi-line @[ ... ] attribute block.
		if attrOpen {
			closeIdx := strings.IndexByte(trimmed, ']')
			if closeIdx >= 0 {
				attrBuf.WriteByte(' ')
				attrBuf.WriteString(trimmed[:closeIdx])
				pendingAttr = append(pendingAttr, parseAttrNames(attrBuf.String())...)
				attrBuf.Reset()
				attrOpen = false
				rest := strings.TrimSpace(trimmed[closeIdx+1:])
				if rest == "" {
					continue
				}
				trimmed = rest
			} else {
				attrBuf.WriteByte(' ')
				attrBuf.WriteString(trimmed)
				continue
			}
		}

		if trimmed == "" || strings.HasPrefix(trimmed, "--") {
			continue
		}

		// Start of block comment or docstring.
		if strings.HasPrefix(trimmed, "/-") {
			isDoc := strings.HasPrefix(trimmed, "/--")
			isMod := strings.HasPrefix(trimmed, "/-!")
			startOffset := 2
			if isDoc || isMod {
				startOffset = 3
			}
			rest := trimmed[startOffset:]
			endIdx, newDepth := scanBlockComment(rest, 1)
			if newDepth == 0 {
				if isDoc {
					pendingDoc = truncateUTF8(collapseWS(rest[:endIdx]), MaxDocBytes)
					pendingAttr = nil
				} else if isMod {
					pendingDoc = ""
					pendingAttr = nil
				}
			} else {
				blockDepth = newDepth
				if isDoc {
					inDocBlock = true
					docBuf.Reset()
					docBuf.WriteString(rest)
					pendingAttr = nil
				} else if isMod {
					inModBlock = true
					pendingDoc = ""
					pendingAttr = nil
				}
			}
			continue
		}

		// Only consider top-level or lightly indented declarations/directives;
		// deeply indented lines inside proof bodies won't start declarations.
		// Still allow namespaces/sections/decls at indentation 0..2.
		indent := leadingSpaces(line)
		if indent > 2 {
			continue
		}

		// Strip inline line comment outside strings for directive/header parsing.
		code := stripLineComment(trimmed)
		if code == "" {
			continue
		}

		// Handle attribute prefixes: @[...] (possibly multiple or inline before decl).
		for strings.HasPrefix(code, "@[") {
			closeIdx := strings.IndexByte(code[2:], ']')
			if closeIdx < 0 {
				attrOpen = true
				attrBuf.Reset()
				attrBuf.WriteString(code[2:])
				code = ""
				break
			}
			pendingAttr = append(pendingAttr, parseAttrNames(code[2:2+closeIdx])...)
			code = strings.TrimSpace(code[2+closeIdx+1:])
		}
		if code == "" {
			continue
		}

		// Scope tracking: namespace / section / end.
		firstTok, rest := splitFirstWord(code)
		switch firstTok {
		case "namespace":
			nsName, _ := splitFirstWord(rest)
			if nsName != "" {
				scopes = append(scopes, scopeEntry{
					isNamespace: true,
					parts:       strings.Split(nsName, "."),
					name:        nsName,
				})
			}
			pendingDoc = ""
			pendingAttr = nil
			continue
		case "section":
			secName, _ := splitFirstWord(rest)
			scopes = append(scopes, scopeEntry{
				isNamespace: false,
				name:        secName,
			})
			pendingDoc = ""
			pendingAttr = nil
			continue
		case "end":
			endName, _ := splitFirstWord(rest)
			scopes = popScope(scopes, endName)
			pendingDoc = ""
			pendingAttr = nil
			continue
		case "public", "noncomputable":
			// Handle `public section` / `noncomputable section`.
			nextTok, nextRest := splitFirstWord(rest)
			if nextTok == "section" {
				secName, _ := splitFirstWord(nextRest)
				scopes = append(scopes, scopeEntry{
					isNamespace: false,
					name:        secName,
				})
				pendingDoc = ""
				pendingAttr = nil
				continue
			}
		}

		// Check for modifier sequence followed by a declaration keyword.
		isPrivate := false
		cur := code
		tok, rem := splitFirstWord(cur)
		for modifiers[tok] {
			if tok == "private" {
				isPrivate = true
			}
			cur = rem
			tok, rem = splitFirstWord(cur)
		}

		if !declKinds[tok] {
			// Non-declaration top-level command (import, open, variable, instance, etc.)
			// resets pending docstrings/attributes.
			if indent == 0 {
				pendingDoc = ""
				pendingAttr = nil
			}
			continue
		}

		kind := tok
		declName, afterName := readLeanIdent(rem)
		if declName == "" || declName == "_" || isPrivate {
			pendingDoc = ""
			pendingAttr = nil
			continue
		}

		// Determine megatheorem status from keyword or attributes.
		mega := kind == "megatheorem"
		for _, a := range pendingAttr {
			if a == "megatheorem" {
				mega = true
				if kind == "theorem" || kind == "lemma" || kind == "axiom" {
					kind = "megatheorem"
				}
			} else if a == "megatheorem_corollary" {
				mega = true
			}
		}

		fullName := qualifyName(scopes, declName)
		shortName := fullName
		if dot := strings.LastIndexByte(fullName, '.'); dot >= 0 {
			shortName = fullName[dot+1:]
		}

		sig := extractSignature(lines, i, afterName)
		refs := ann.LookupDeclOnly(module, fullName, shortName)

		decls = append(decls, Decl{
			Name:    fullName,
			Short:   shortName,
			Kind:    kind,
			Area:    area,
			Subarea: subarea,
			Module:  module,
			File:    relSlash,
			Line:    i + 1,
			Sig:     sig,
			Doc:     pendingDoc,
			Mega:    mega,
			Refs:    refs,
		})

		pendingDoc = ""
		pendingAttr = nil
	}

	return decls
}

func scanBlockComment(s string, depth int) (endIdx int, newDepth int) {
	for i := 0; i < len(s)-1; i++ {
		if s[i] == '/' && s[i+1] == '-' {
			depth++
			i++
		} else if s[i] == '-' && s[i+1] == '/' {
			depth--
			if depth == 0 {
				return i, 0
			}
			i++
		}
	}
	return len(s), depth
}

func parseAttrNames(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		// Strip optional +/- or local/scoped prefix inside @[...].
		p = strings.TrimLeft(p, "+-")
		tok, _ := splitFirstWord(p)
		if tok == "local" || tok == "scoped" {
			_, rem := splitFirstWord(p)
			tok, _ = splitFirstWord(rem)
		}
		if tok != "" {
			out = append(out, tok)
		}
	}
	return out
}

func leadingSpaces(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' {
			n++
		} else if s[i] == '\t' {
			n += 2
		} else {
			break
		}
	}
	return n
}

func stripLineComment(s string) string {
	inStr := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			continue
		}
		if c == '-' && i+1 < len(s) && s[i+1] == '-' {
			return strings.TrimSpace(s[:i])
		}
	}
	return strings.TrimSpace(s)
}

func splitFirstWord(s string) (word, rest string) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", ""
	}
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' || s[i] == '\t' {
			return s[:i], strings.TrimSpace(s[i+1:])
		}
	}
	return s, ""
}

func readLeanIdent(s string) (ident, rest string) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", ""
	}
	i := 0
	inGuillemet := false
	for i < len(s) {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == '«' {
			inGuillemet = true
			i += size
			continue
		}
		if inGuillemet {
			if r == '»' {
				inGuillemet = false
			}
			i += size
			continue
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '.' || r == '\'' || r == '!' || r == '?' || (r >= 0x2070 && r <= 0x209F) {
			i += size
			continue
		}
		break
	}
	if i == 0 {
		return "", s
	}
	return strings.TrimRight(s[:i], "."), strings.TrimSpace(s[i:])
}

func qualifyName(scopes []scopeEntry, declName string) string {
	var nsParts []string
	for _, sc := range scopes {
		if sc.isNamespace {
			nsParts = append(nsParts, sc.parts...)
		}
	}
	if len(nsParts) == 0 {
		return declName
	}
	prefix := strings.Join(nsParts, ".")
	if strings.HasPrefix(declName, prefix+".") {
		return declName
	}
	return prefix + "." + declName
}

func popScope(scopes []scopeEntry, endName string) []scopeEntry {
	if len(scopes) == 0 {
		return scopes
	}
	if endName == "" {
		return scopes[:len(scopes)-1]
	}
	// Exact match from top of stack.
	for i := len(scopes) - 1; i >= 0; i-- {
		if scopes[i].name == endName {
			return scopes[:i]
		}
		// Handle `namespace A.B` closed by `end B`.
		if scopes[i].isNamespace && len(scopes[i].parts) > 1 {
			last := scopes[i].parts[len(scopes[i].parts)-1]
			if last == endName {
				scopes[i].parts = scopes[i].parts[:len(scopes[i].parts)-1]
				scopes[i].name = strings.Join(scopes[i].parts, ".")
				return scopes[:i+1]
			}
		}
	}
	// Fallback: pop top.
	return scopes[:len(scopes)-1]
}

func extractSignature(lines []string, startLine int, firstLineRest string) string {
	var b strings.Builder
	appendPart := func(part string) bool {
		part = stripLineComment(part)
		if part == "" {
			return false
		}
		if cut, stop := cutBeforeBody(part); stop {
			if cut != "" {
				if b.Len() > 0 {
					b.WriteByte(' ')
				}
				b.WriteString(cut)
			}
			return true
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(part)
		return b.Len() >= MaxSigBytes+160
	}

	if appendPart(firstLineRest) {
		return truncateUTF8(collapseWS(b.String()), MaxSigBytes)
	}
	maxLine := min(len(lines), startLine+8)
	for j := startLine + 1; j < maxLine; j++ {
		raw := strings.TrimRight(lines[j], "\r")
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "/--") || strings.HasPrefix(trimmed, "/-!") || strings.HasPrefix(trimmed, "@[") {
			break
		}
		// Stop if a new top-level directive/declaration starts.
		if leadingSpaces(raw) == 0 {
			w, _ := splitFirstWord(trimmed)
			if declKinds[w] || modifiers[w] || w == "namespace" || w == "end" || w == "section" || w == "instance" || w == "example" {
				break
			}
		}
		if appendPart(trimmed) {
			break
		}
	}
	return truncateUTF8(collapseWS(b.String()), MaxSigBytes)
}

func cutBeforeBody(s string) (prefix string, found bool) {
	inStr := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			continue
		}
		if c == ':' && i+1 < len(s) && s[i+1] == '=' {
			return strings.TrimSpace(s[:i]), true
		}
		if strings.HasPrefix(s[i:], "where") {
			prevOK := i == 0 || s[i-1] == ' ' || s[i-1] == '\t'
			nextIdx := i + 5
			nextOK := nextIdx == len(s) || s[nextIdx] == ' ' || s[nextIdx] == '\t'
			if prevOK && nextOK {
				return strings.TrimSpace(s[:i]), true
			}
		}
	}
	return s, false
}

func collapseWS(s string) string {
	fields := strings.Fields(s)
	return strings.Join(fields, " ")
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	const ellipsis = "…"
	limit := maxBytes - len(ellipsis)
	if limit <= 0 {
		return ""
	}
	cut := 0
	for i := range s {
		if i > limit {
			break
		}
		cut = i
	}
	return strings.TrimRight(s[:cut], " ") + ellipsis
}
