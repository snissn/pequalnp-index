package leanparse

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseSource_NamespacesAttrsAndKinds(t *testing.T) {
	src := `module
public import Mathlib.Algebra.Lie.Basic

/-!
# Sample Module Doc
Ignored as declaration doc.
-/

public section

namespace PaperLib.Algebra.Lie

/-- A Lie bialgebra structure over a commutative ring. -/
structure LieBialgebra (R L : Type*) [CommRing R] where
  cobracket : L → L

private theorem helper_hidden (x : Nat) : x = x := rfl

/-- Drinfeld's coboundary theorem for semisimple Lie algebras. -/
@[simp, megatheorem]
theorem drinfeld_coboundary (R L : Type*) : True := by
  trivial

/-- Canonical external megatheorem pillar. -/
megatheorem kac_roan_wakimoto_minimal_qhr (x : Nat) :
    x = x

@[megatheorem_corollary]
def qhrReducedModule (x : Nat) : Nat := x

end PaperLib.Algebra.Lie
`

	decls := ParseSource(src, "PaperLib/Algebra/Lie/Bialgebra.lean", nil, nil)
	if len(decls) != 4 {
		t.Fatalf("expected 4 public decls (private skipped), got %d: %+v", len(decls), decls)
	}

	if decls[0].Name != "PaperLib.Algebra.Lie.LieBialgebra" || decls[0].Short != "LieBialgebra" {
		t.Fatalf("decl[0] name mismatch: %+v", decls[0])
	}
	if decls[0].Kind != "structure" || decls[0].Area != "Algebra" || decls[0].Subarea != "Lie" {
		t.Fatalf("decl[0] metadata mismatch: %+v", decls[0])
	}
	if decls[0].Module != "PaperLib.Algebra.Lie.Bialgebra" {
		t.Fatalf("decl[0] module mismatch: %q", decls[0].Module)
	}
	if !strings.Contains(decls[0].Doc, "Lie bialgebra structure") {
		t.Fatalf("decl[0] doc mismatch: %q", decls[0].Doc)
	}
	if strings.Contains(decls[0].Sig, "where") {
		t.Fatalf("decl[0] sig should stop before where: %q", decls[0].Sig)
	}

	if decls[1].Short != "drinfeld_coboundary" || !decls[1].Mega || decls[1].Kind != "megatheorem" {
		t.Fatalf("decl[1] megatheorem attr mismatch: %+v", decls[1])
	}
	if decls[2].Short != "kac_roan_wakimoto_minimal_qhr" || !decls[2].Mega || decls[2].Kind != "megatheorem" {
		t.Fatalf("decl[2] megatheorem keyword mismatch: %+v", decls[2])
	}
	if decls[3].Short != "qhrReducedModule" || !decls[3].Mega || decls[3].Kind != "def" {
		t.Fatalf("decl[3] megatheorem_corollary mismatch: %+v", decls[3])
	}
}

func TestParseSource_TruncationLimits(t *testing.T) {
	longDoc := strings.Repeat("αβγδε ", 80)
	longSig := strings.Repeat("(x : Nat) → ", 40) + "Nat"
	src := "/-- " + longDoc + " -/\ndef bigDecl " + longSig + " := 0\n"
	decls := ParseSource(src, "PaperLib/Analysis/ODE/Test.lean", nil, nil)
	if len(decls) != 1 {
		t.Fatalf("expected 1 decl, got %d", len(decls))
	}
	if len(decls[0].Doc) > MaxDocBytes {
		t.Fatalf("doc exceeds MaxDocBytes: %d > %d", len(decls[0].Doc), MaxDocBytes)
	}
	if len(decls[0].Sig) > MaxSigBytes {
		t.Fatalf("sig exceeds MaxSigBytes: %d > %d", len(decls[0].Sig), MaxSigBytes)
	}
}

func TestTaxonomyAndAnnotations(t *testing.T) {
	tmp := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tmp, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	taxJSON := `{
  "schema_version": 1,
  "areas": {"Algebra": {}, "Topology": {}},
  "legacy_l2_redirects": {
    "Topology/BMetricSpace": {"target": "Topology/MetricSpace", "reason": "test"}
  }
}`
	if err := os.WriteFile(filepath.Join(tmp, "scripts", "canonical_l2_taxonomy.json"), []byte(taxJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	tax, err := LoadTaxonomy(tmp)
	if err != nil {
		t.Fatalf("LoadTaxonomy: %v", err)
	}
	area, sub := tax.NormalizeAreaSubarea("PaperLib/Topology/BMetricSpace/Foo.lean")
	if area != "Topology" || sub != "MetricSpace" {
		t.Fatalf("expected Topology/MetricSpace, got %s/%s", area, sub)
	}

	annDir := filepath.Join(tmp, "annotations", "PaperLib", "Algebra", "Lie")
	if err := os.MkdirAll(annDir, 0o755); err != nil {
		t.Fatal(err)
	}
	jsonl := `{"relation":"exactMatch","object":[{"location":{"module":"PaperLib.Algebra.Lie.Test","declaration":"LieAlgebra.Heisenberg"}}],"subject":[{"uri":"https://doi.org/10.1007/test","citation":{"title":"Lie Groups","author":[{"family":"Hall","given":"Brian"}],"issued":{"date-parts":[[2015]]},"DOI":"10.1007/test"}}]}
`
	if err := os.WriteFile(filepath.Join(annDir, "Test.jsonl"), []byte(jsonl), 0o644); err != nil {
		t.Fatal(err)
	}
	ann, err := LoadAnnotations(tmp)
	if err != nil {
		t.Fatalf("LoadAnnotations: %v", err)
	}
	refs := ann.Lookup("PaperLib.Algebra.Lie.Test", "PaperLib.LieAlgebra.Heisenberg", "Heisenberg")
	if len(refs) != 1 || refs[0].Title != "Lie Groups" || refs[0].Authors != "Hall" || refs[0].Year != 2015 || refs[0].DOI != "10.1007/test" {
		t.Fatalf("unexpected refs: %+v", refs)
	}
}
