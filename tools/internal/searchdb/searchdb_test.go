package searchdb

import (
	"archive/tar"
	"compress/gzip"
	"crypto/rand"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/snissn/gomap/TreeDB/readonly"
)

func createSampleRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite("scripts/canonical_l2_taxonomy.json", `{
  "schema_version": 1,
  "areas": {"Algebra": {}, "Topology": {}},
  "legacy_l2_redirects": {
    "Topology/BMetricSpace": {"target": "Topology/MetricSpace", "reason": "test"}
  }
}`)

	mustWrite("PaperLib/Algebra/Lie/Bialgebra.lean", `module
namespace PaperLib.Algebra.Lie

/-- A Lie bialgebra structure over a commutative ring. -/
structure LieBialgebra (R L : Type*) where
  cobracket : L → L

/-- Drinfeld's coboundary criterion for semisimple Lie algebras. -/
theorem isCoboundary_of_isKilling (R L : Type*) : True := by
  trivial

/-- Kac-Roan-Wakimoto minimal quantum Hamiltonian reduction. -/
megatheorem kac_roan_wakimoto_minimal_qhr (x : Nat) : x = x

private theorem secret_helper : True := trivial

end PaperLib.Algebra.Lie
`)

	mustWrite("PaperLib/Topology/BMetricSpace/Complete.lean", `module
namespace PaperLib.Topology.MetricSpace

/-- A complete metric space carrier. -/
class CompleteSpace (X : Type*) where
  complete : True

/-- Banach fixed point theorem. -/
lemma banach_fixed_point (X : Type*) : True := trivial

end PaperLib.Topology.MetricSpace
`)

	mustWrite("annotations/PaperLib/Algebra/Lie/Bialgebra.jsonl",
		`{"relation":"exactMatch","object":[{"location":{"module":"PaperLib.Algebra.Lie.Bialgebra","declaration":"Algebra.Lie.LieBialgebra"}}],"subject":[{"uri":"https://doi.org/10.1007/drinfeld","citation":{"title":"Quantum Groups and Lie Bialgebras","author":[{"family":"Drinfeld","given":"V."}],"issued":{"date-parts":[[1987]]},"DOI":"10.1007/drinfeld"}}]}
`)
	return repo
}

func TestEndToEnd_BuildPackUnpackReopenSearchAndFacets(t *testing.T) {
	repo := createSampleRepo(t)
	workDir := filepath.Join(t.TempDir(), "work")
	outDir := filepath.Join(t.TempDir(), "out")

	manifest, err := BuildIndex(BuildOptions{
		RepoDir:   repo,
		WorkDir:   workDir,
		CommitSHA: "deadbeef",
		Workers:   2,
	})
	if err != nil {
		t.Fatalf("BuildIndex: %v", err)
	}
	if manifest.TotalFiles != 2 {
		t.Fatalf("expected 2 files, got %d", manifest.TotalFiles)
	}
	if manifest.TotalDecls != 5 {
		t.Fatalf("expected 5 public decls, got %d", manifest.TotalDecls)
	}
	if manifest.MegatheoremCount != 1 {
		t.Fatalf("expected 1 megatheorem, got %d", manifest.MegatheoremCount)
	}
	if manifest.AnnotatedCount != 1 {
		t.Fatalf("expected 1 annotated decl, got %d", manifest.AnnotatedCount)
	}

	packedManifest, err := PackDir(workDir, outDir, manifest, DefaultMaxPackMB)
	if err != nil {
		t.Fatalf("PackDir: %v", err)
	}
	if packedManifest.PackBytes <= 0 || packedManifest.PackSHA256 == "" {
		t.Fatalf("expected non-empty pack metadata: %+v", packedManifest)
	}
	for _, fn := range []string{DefaultPackFileName, "manifest.json", "SHA256SUMS"} {
		if _, err := os.Stat(filepath.Join(outDir, fn)); err != nil {
			t.Fatalf("expected output artifact %s: %v", fn, err)
		}
	}

	unpackDir := filepath.Join(t.TempDir(), "unpacked")
	packPath := filepath.Join(outDir, DefaultPackFileName)
	if err := UnpackTarGz(packPath, unpackDir, DefaultMaxPackMB); err != nil {
		t.Fatalf("UnpackTarGz: %v", err)
	}

	eng, err := OpenEngine(unpackDir)
	if err != nil {
		t.Fatalf("OpenEngine (ReadOnly): %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Stats check.
	stats := eng.Stats()
	if stats.Manifest.TotalDecls != 5 {
		t.Fatalf("stats TotalDecls=%d, want 5", stats.Manifest.TotalDecls)
	}

	// Empty query (browse mode) with live facets.
	browse, err := eng.Search(SearchQuery{Limit: 10})
	if err != nil {
		t.Fatalf("browse Search: %v", err)
	}
	if browse.Total != 5 || len(browse.Hits) != 5 {
		t.Fatalf("browse expected 5 hits, got total=%d hits=%d", browse.Total, len(browse.Hits))
	}
	if browse.Facets.Megatheorems != 1 || browse.Facets.Carriers != 2 {
		t.Fatalf("unexpected browse facets: %+v", browse.Facets)
	}

	// Exact + citation search.
	res, err := eng.Search(SearchQuery{Q: "drinfeld"})
	if err != nil {
		t.Fatalf("search drinfeld: %v", err)
	}
	if res.Total < 1 {
		t.Fatalf("expected drinfeld hits, got 0")
	}

	// Identifier containing indexed stopwords (`of`) must match cleanly.
	stopRes, err := eng.Search(SearchQuery{Q: "isCoboundary_of_isKilling"})
	if err != nil {
		t.Fatalf("search isCoboundary_of_isKilling: %v", err)
	}
	if stopRes.Total != 1 || stopRes.Hits[0].Short != "isCoboundary_of_isKilling" {
		t.Fatalf("expected isCoboundary_of_isKilling hit, got %+v", stopRes)
	}

	// Prefix search for as-you-type responsiveness.
	pref, err := eng.Search(SearchQuery{Q: "bialg"})
	if err != nil {
		t.Fatalf("prefix search bialg: %v", err)
	}
	if pref.Total < 1 || pref.Hits[0].Short != "LieBialgebra" {
		t.Fatalf("expected LieBialgebra on prefix 'bialg', got %+v", pref.Hits)
	}
	if len(pref.Hits[0].Refs) != 1 || pref.Hits[0].Refs[0].Authors != "Drinfeld" {
		t.Fatalf("expected citation attached to LieBialgebra, got %+v", pref.Hits[0].Refs)
	}

	// Faceted filters: megaOnly, carriersOnly, area.
	megaRes, err := eng.Search(SearchQuery{MegaOnly: true})
	if err != nil {
		t.Fatalf("megaOnly search: %v", err)
	}
	if megaRes.Total != 1 || megaRes.Hits[0].Short != "kac_roan_wakimoto_minimal_qhr" {
		t.Fatalf("unexpected megaOnly result: %+v", megaRes)
	}

	carrierRes, err := eng.Search(SearchQuery{CarriersOnly: true, Area: "Topology"})
	if err != nil {
		t.Fatalf("carriers+area search: %v", err)
	}
	if carrierRes.Total != 1 || carrierRes.Hits[0].Short != "CompleteSpace" || carrierRes.Hits[0].Subarea != "MetricSpace" {
		t.Fatalf("unexpected topology carrier result (taxonomy redirect should apply): %+v", carrierRes.Hits)
	}

	// Module lookup.
	modRes, err := eng.Module("PaperLib.Algebra.Lie.Bialgebra")
	if err != nil {
		t.Fatalf("Module: %v", err)
	}
	if len(modRes.Decls) != 3 || modRes.File != "PaperLib/Algebra/Lie/Bialgebra.lean" {
		t.Fatalf("unexpected module result: %+v", modRes)
	}
}

func TestUnpackTarGz_RejectsPathTraversalAndCorruptArchive(t *testing.T) {
	// 1. Corrupt gzip.
	corruptPath := filepath.Join(t.TempDir(), "corrupt.tar.gz")
	if err := os.WriteFile(corruptPath, []byte("not-a-gzip"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := UnpackTarGz(corruptPath, filepath.Join(t.TempDir(), "d1"), 95); err == nil {
		t.Fatal("expected error for corrupt gzip")
	}

	// 2. Path traversal entry.
	travPath := filepath.Join(t.TempDir(), "traversal.tar.gz")
	f, err := os.Create(travPath)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	body := []byte("evil")
	if err := tw.WriteHeader(&tar.Header{
		Name:     "../escape.txt",
		Mode:     0o644,
		Size:     int64(len(body)),
		Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	_ = gz.Close()
	_ = f.Close()

	if err := UnpackTarGz(travPath, filepath.Join(t.TempDir(), "d2"), 95); err == nil {
		t.Fatal("expected error for path traversal tar entry")
	}

	// 3. Symlink entry.
	symPath := filepath.Join(t.TempDir(), "symlink.tar.gz")
	f2, err := os.Create(symPath)
	if err != nil {
		t.Fatal(err)
	}
	gz2 := gzip.NewWriter(f2)
	tw2 := tar.NewWriter(gz2)
	if err := tw2.WriteHeader(&tar.Header{
		Name:     "link",
		Linkname: "/etc/passwd",
		Typeflag: tar.TypeSymlink,
	}); err != nil {
		t.Fatal(err)
	}
	_ = tw2.Close()
	_ = gz2.Close()
	_ = f2.Close()

	if err := UnpackTarGz(symPath, filepath.Join(t.TempDir(), "d3"), 95); err == nil {
		t.Fatal("expected error for symlink tar entry")
	}
}

func TestPackDir_EnforcesBudget(t *testing.T) {
	work := t.TempDir()
	// Create a 2 MiB incompressible file to exceed a 1 MiB budget.
	data := make([]byte, 2<<20)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "payload.bin"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := PackDir(work, filepath.Join(t.TempDir(), "out"), &Manifest{SchemaVersion: SchemaVersion}, 1)
	if err == nil {
		t.Fatal("expected PackDir to fail when pack exceeds maxPackMB")
	}
}

func TestBlockPackingAndModuleRefHydration(t *testing.T) {
	repo := t.TempDir()
	var sb strings.Builder
	sb.WriteString("module\nnamespace PaperLib.Statistics.Survey\n")
	for i := 1; i <= 130; i++ {
		fmt.Fprintf(&sb, "theorem thm_%03d (x : Nat) : x = x := rfl\n", i)
	}
	sb.WriteString("end PaperLib.Statistics.Survey\n")

	leanPath := filepath.Join(repo, "PaperLib", "Statistics", "Survey", "Horvitz.lean")
	if err := os.MkdirAll(filepath.Dir(leanPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(leanPath, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	annPath := filepath.Join(repo, "annotations", "PaperLib", "Statistics", "Survey", "Horvitz.jsonl")
	if err := os.MkdirAll(filepath.Dir(annPath), 0o755); err != nil {
		t.Fatal(err)
	}
	jsonl := `{"relation":"relatedMatch","object":[{"location":{"module":"PaperLib.Statistics.Survey.Horvitz"}}],"subject":[{"uri":"https://doi.org/10.2307/ht","citation":{"title":"A Generalization of Sampling Without Replacement","author":[{"family":"Horvitz"},{"family":"Thompson"}],"issued":{"date-parts":[[1952]]},"DOI":"10.2307/ht"}}]}
`
	if err := os.WriteFile(annPath, []byte(jsonl), 0o644); err != nil {
		t.Fatal(err)
	}

	workDir := filepath.Join(t.TempDir(), "work")
	manifest, err := BuildIndex(BuildOptions{RepoDir: repo, WorkDir: workDir, Workers: 1})
	if err != nil {
		t.Fatalf("BuildIndex: %v", err)
	}
	if manifest.TotalDecls != 130 || manifest.AnnotatedCount != 130 {
		t.Fatalf("expected 130 decls / 130 annotated, got %+v", manifest)
	}

	eng, err := OpenEngine(workDir)
	if err != nil {
		t.Fatalf("OpenEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Verify searching module-level citation author finds results and lazily attaches modrefs.
	res, err := eng.Search(SearchQuery{Q: "horvitz thompson", Limit: 10})
	if err != nil {
		t.Fatalf("search horvitz thompson: %v", err)
	}
	if res.Total == 0 || len(res.Hits) == 0 {
		t.Fatalf("expected hits for module-level citation author, got %+v", res)
	}
	if len(res.Hits[0].Refs) != 1 || res.Hits[0].Refs[0].Authors != "Horvitz, Thompson" {
		t.Fatalf("expected lazily merged modrefs on search hit, got %+v", res.Hits[0].Refs)
	}

	// Verify pagination across the 3rd 64-decl block (ids 129..130).
	page3, err := eng.Search(SearchQuery{Offset: 128, Limit: 10})
	if err != nil {
		t.Fatalf("browse page 3: %v", err)
	}
	if len(page3.Hits) != 2 || page3.Hits[0].ID != 129 || page3.Hits[1].ID != 130 {
		t.Fatalf("expected IDs 129..130 from 3rd dblk, got %+v", page3.Hits)
	}
	if len(page3.Hits[1].Refs) != 1 || page3.Hits[1].Refs[0].Year != 1952 {
		t.Fatalf("expected modrefs on 3rd-block hit, got %+v", page3.Hits[1].Refs)
	}

	// Verify Module() returns all 130 decls with modrefs hydrated.
	mod, err := eng.Module("PaperLib.Statistics.Survey.Horvitz")
	if err != nil {
		t.Fatalf("Module: %v", err)
	}
	if len(mod.Decls) != 130 || len(mod.Decls[129].Refs) != 1 {
		t.Fatalf("expected 130 module decls with modrefs, got len=%d refs=%+v", len(mod.Decls), mod.Decls[len(mod.Decls)-1].Refs)
	}
}

type countingReaderAt struct {
	f     *os.File
	calls *atomic.Int64
	bytes *atomic.Int64
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.f.ReadAt(p, off)
	c.calls.Add(1)
	c.bytes.Add(int64(n))
	return n, err
}

func (c *countingReaderAt) Close() error {
	return c.f.Close()
}

func TestRemoteValueLogLazyOpenAndSearch(t *testing.T) {
	repo := createSampleRepo(t)
	workDir := filepath.Join(t.TempDir(), "work")
	outDir := filepath.Join(t.TempDir(), "out")

	manifest, err := BuildIndex(BuildOptions{
		RepoDir:   repo,
		WorkDir:   workDir,
		CommitSHA: "cafebabe",
		Workers:   2,
	})
	if err != nil {
		t.Fatalf("BuildIndex: %v", err)
	}

	packed, err := PackDir(workDir, outDir, manifest, DefaultMaxPackMB)
	if err != nil {
		t.Fatalf("PackDir: %v", err)
	}
	if packed.MetaFile != DefaultMetaFileName || packed.MetaBytes <= 0 || packed.MetaSHA256 == "" {
		t.Fatalf("expected valid meta pack metadata, got %+v", packed)
	}
	if packed.BlockSize != DefaultRangeBlockSize {
		t.Fatalf("expected BlockSize=%d, got %d", DefaultRangeBlockSize, packed.BlockSize)
	}
	if len(packed.RemoteSegments) == 0 {
		t.Fatalf("expected len(RemoteSegments) > 0, got 0")
	}
	metaPackPath := filepath.Join(outDir, DefaultMetaFileName)
	if _, err := os.Stat(metaPackPath); err != nil {
		t.Fatalf("expected %s to exist: %v", DefaultMetaFileName, err)
	}

	var totalSegBytes int64
	for _, seg := range packed.RemoteSegments {
		if seg.Size <= 0 || seg.Blocks <= 0 || seg.SHA256 == "" {
			t.Fatalf("invalid remote segment metadata: %+v", seg)
		}
		if seg.URL != "./release/segments/"+seg.Path {
			t.Fatalf("unexpected remote segment URL %q for path %q", seg.URL, seg.Path)
		}
		segDiskPath := filepath.Join(outDir, "segments", filepath.FromSlash(seg.Path))
		st, err := os.Stat(segDiskPath)
		if err != nil {
			t.Fatalf("expected segment file %s: %v", segDiskPath, err)
		}
		if st.Size() != seg.Size {
			t.Fatalf("segment %s size mismatch: stat=%d manifest=%d", seg.Path, st.Size(), seg.Size)
		}
		totalSegBytes += seg.Size
	}
	t.Logf("pack_bytes=%d meta_bytes=%d remote_segments=%d total_segment_bytes=%d",
		packed.PackBytes, packed.MetaBytes, len(packed.RemoteSegments), totalSegBytes)

	// Unpack ONLY formal-papers-meta.tar.gz and assert 0 .log files exist on disk.
	metaUnpackDir := filepath.Join(t.TempDir(), "meta_unpacked")
	if err := UnpackTarGz(metaPackPath, metaUnpackDir, DefaultMaxPackMB); err != nil {
		t.Fatalf("UnpackTarGz(meta): %v", err)
	}
	var foundLogs []string
	if err := filepath.WalkDir(metaUnpackDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".log") {
			foundLogs = append(foundLogs, path)
		}
		return nil
	}); err != nil {
		t.Fatalf("walk metaUnpackDir: %v", err)
	}
	if len(foundLogs) != 0 {
		t.Fatalf("expected 0 .log files in meta unpack dir, found: %v", foundLogs)
	}

	// Unpack full pack for baseline parity comparison.
	fullUnpackDir := filepath.Join(t.TempDir(), "full_unpacked")
	if err := UnpackTarGz(filepath.Join(outDir, DefaultPackFileName), fullUnpackDir, DefaultMaxPackMB); err != nil {
		t.Fatalf("UnpackTarGz(full): %v", err)
	}
	fullEng, err := OpenEngine(fullUnpackDir)
	if err != nil {
		t.Fatalf("OpenEngine(full): %v", err)
	}
	defer func() { _ = fullEng.Close() }()

	// Open meta-only dir with counting io.ReaderAt remote segments.
	var readCalls atomic.Int64
	var readBytes atomic.Int64
	remoteSegs := make([]readonly.RemoteSegment, 0, len(packed.RemoteSegments))
	for _, seg := range packed.RemoteSegments {
		segDiskPath := filepath.Join(outDir, "segments", filepath.FromSlash(seg.Path))
		f, err := os.Open(segDiskPath)
		if err != nil {
			t.Fatalf("open remote segment %s: %v", segDiskPath, err)
		}
		r := &countingReaderAt{f: f, calls: &readCalls, bytes: &readBytes}
		var _ io.ReaderAt = r
		var _ io.Closer = r
		remoteSegs = append(remoteSegs, readonly.RemoteSegment{
			Path:   seg.Path,
			Size:   seg.Size,
			Reader: r,
			Closer: r,
		})
	}

	remoteEng, err := OpenEngineReadOnlyRemote(metaUnpackDir, remoteSegs)
	if err != nil {
		t.Fatalf("OpenEngineReadOnlyRemote: %v", err)
	}
	defer func() { _ = remoteEng.Close() }()

	if !reflect.DeepEqual(remoteEng.Stats(), fullEng.Stats()) {
		t.Fatalf("Stats mismatch:\nremote=%+v\nfull=%+v", remoteEng.Stats(), fullEng.Stats())
	}

	queries := []SearchQuery{
		{Limit: 10},
		{Q: "drinfeld"},
		{Q: "isCoboundary_of_isKilling"},
		{Q: "bialg"},
		{MegaOnly: true},
		{CarriersOnly: true, Area: "Topology"},
	}
	for _, q := range queries {
		got, err := remoteEng.Search(q)
		if err != nil {
			t.Fatalf("remoteEng.Search(%+v): %v", q, err)
		}
		want, err := fullEng.Search(q)
		if err != nil {
			t.Fatalf("fullEng.Search(%+v): %v", q, err)
		}
		got.ElapsedMs = 0
		want.ElapsedMs = 0
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("Search(%+v) parity mismatch:\nremote=%+v\nfull=%+v", q, got, want)
		}
	}

	gotMod, err := remoteEng.Module("PaperLib.Algebra.Lie.Bialgebra")
	if err != nil {
		t.Fatalf("remoteEng.Module: %v", err)
	}
	wantMod, err := fullEng.Module("PaperLib.Algebra.Lie.Bialgebra")
	if err != nil {
		t.Fatalf("fullEng.Module: %v", err)
	}
	if !reflect.DeepEqual(gotMod, wantMod) {
		t.Fatalf("Module parity mismatch:\nremote=%+v\nfull=%+v", gotMod, wantMod)
	}

	if readCalls.Load() == 0 || readBytes.Load() == 0 {
		t.Fatalf("expected lazy remote ReadAt calls > 0, got calls=%d bytes=%d", readCalls.Load(), readBytes.Load())
	}
	t.Logf("lazy remote ReadAt calls=%d bytes=%d", readCalls.Load(), readBytes.Load())
}

func TestAtlasAreaPapersAndRandomMega(t *testing.T) {
	repo := t.TempDir()
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite("scripts/canonical_l2_taxonomy.json", `{
  "schema_version": 1,
  "areas": {
    "Algebra": {"description": "Lie algebras, quantum groups, and commutative rings."},
    "Topology": {"description": "Metric and general topological spaces."}
  },
  "legacy_l2_redirects": {
    "Topology/BMetricSpace": {"target": "Topology/MetricSpace", "reason": "test"}
  }
}`)

	mustWrite("PaperLib/Algebra/Lie/Bialgebra.lean", `module
namespace PaperLib.Algebra.Lie

/-- Drinfeld's coboundary criterion for semisimple Lie algebras. -/
theorem isCoboundary_of_isKilling (R L : Type*) : True := trivial

/-- A Lie bialgebra structure over a commutative ring. -/
structure LieBialgebra (R L : Type*) where
  cobracket : L → L

/-- Helper definition for the Lie bracket. -/
def lieBracketHelper (x : Nat) : Nat := x

/-- Kac-Roan-Wakimoto minimal quantum Hamiltonian reduction. -/
megatheorem kac_roan_wakimoto_minimal_qhr (x : Nat) : x = x

end PaperLib.Algebra.Lie
`)

	mustWrite("PaperLib/Algebra/Ring/Noetherian.lean", `module
namespace PaperLib.Algebra.Ring

/-- Hilbert basis theorem for polynomial rings. -/
megatheorem hilbert_basis_thm (x : Nat) : x = x

/-- A Noetherian ring predicate. -/
class IsNoetherian (R : Type*) where
  acc : True

end PaperLib.Algebra.Ring
`)

	mustWrite("PaperLib/Topology/BMetricSpace/Complete.lean", `module
namespace PaperLib.Topology.MetricSpace

/-- A complete metric space carrier. -/
class CompleteSpace (X : Type*) where
  complete : True

/-- Banach fixed point theorem. -/
lemma banach_fixed_point (X : Type*) : True := trivial

end PaperLib.Topology.MetricSpace
`)

	// Module-level citation on Bialgebra.lean so theorem, structure, def, and megatheorem all link to Drinfeld (1987).
	mustWrite("annotations/PaperLib/Algebra/Lie/Bialgebra.jsonl",
		`{"relation":"exactMatch","object":[{"location":{"module":"PaperLib.Algebra.Lie.Bialgebra"}}],"subject":[{"uri":"https://doi.org/10.1007/drinfeld","citation":{"title":"Quantum Groups and Lie Bialgebras","author":[{"family":"Drinfeld","given":"V."}],"issued":{"date-parts":[[1987]]},"DOI":"10.1007/drinfeld"}}]}
`)
	// Module-level citation on Noetherian.lean.
	mustWrite("annotations/PaperLib/Algebra/Ring/Noetherian.jsonl",
		`{"relation":"exactMatch","object":[{"location":{"module":"PaperLib.Algebra.Ring.Noetherian"}}],"subject":[{"uri":"https://doi.org/10.1007/hilbert","citation":{"title":"Ueber die Theorie der algebraischen Formen","author":[{"family":"Hilbert","given":"D."}],"issued":{"date-parts":[[1890]]},"DOI":"10.1007/hilbert"}}]}
`)

	workDir := filepath.Join(t.TempDir(), "work")
	outDir := filepath.Join(t.TempDir(), "out")
	manifest, err := BuildIndex(BuildOptions{
		RepoDir:   repo,
		WorkDir:   workDir,
		CommitSHA: "atlas123",
		Workers:   2,
	})
	if err != nil {
		t.Fatalf("BuildIndex: %v", err)
	}
	packed, err := PackDir(workDir, outDir, manifest, DefaultMaxPackMB)
	if err != nil {
		t.Fatalf("PackDir: %v", err)
	}

	// Open local engine.
	fullUnpackDir := filepath.Join(t.TempDir(), "full_unpacked")
	if err := UnpackTarGz(filepath.Join(outDir, DefaultPackFileName), fullUnpackDir, DefaultMaxPackMB); err != nil {
		t.Fatalf("UnpackTarGz(full): %v", err)
	}
	localEng, err := OpenEngine(fullUnpackDir)
	if err != nil {
		t.Fatalf("OpenEngine: %v", err)
	}
	defer func() { _ = localEng.Close() }()

	// Open remote lazy-range engine.
	metaUnpackDir := filepath.Join(t.TempDir(), "meta_unpacked")
	if err := UnpackTarGz(filepath.Join(outDir, DefaultMetaFileName), metaUnpackDir, DefaultMaxPackMB); err != nil {
		t.Fatalf("UnpackTarGz(meta): %v", err)
	}
	var readCalls, readBytes atomic.Int64
	remoteSegs := make([]readonly.RemoteSegment, 0, len(packed.RemoteSegments))
	for _, seg := range packed.RemoteSegments {
		segDiskPath := filepath.Join(outDir, "segments", filepath.FromSlash(seg.Path))
		f, err := os.Open(segDiskPath)
		if err != nil {
			t.Fatalf("open remote segment: %v", err)
		}
		r := &countingReaderAt{f: f, calls: &readCalls, bytes: &readBytes}
		remoteSegs = append(remoteSegs, readonly.RemoteSegment{
			Path:   seg.Path,
			Size:   seg.Size,
			Reader: r,
			Closer: r,
		})
	}
	remoteEng, err := OpenEngineReadOnlyRemote(metaUnpackDir, remoteSegs)
	if err != nil {
		t.Fatalf("OpenEngineReadOnlyRemote: %v", err)
	}
	defer func() { _ = remoteEng.Close() }()

	verify := func(label string, eng *Engine) (*AtlasData, *AreaDetailResult, *AreaDetailResult, *AreaDetailResult, *PaperDetailResult, *RandomMegaResult, SearchResult) {
		t.Helper()

		atlas, err := eng.Atlas()
		if err != nil {
			t.Fatalf("%s Atlas: %v", label, err)
		}
		if len(atlas.Areas) != 2 {
			t.Fatalf("%s expected 2 atlas areas, got %d", label, len(atlas.Areas))
		}
		alg := atlas.Areas[0]
		if alg.Name != "Algebra" || alg.Description != "Lie algebras, quantum groups, and commutative rings." {
			t.Fatalf("%s unexpected Algebra atlas entry: %+v", label, alg)
		}
		if alg.Files != 2 || alg.Decls != 6 || alg.Megatheorems != 2 || alg.Papers != 2 {
			t.Fatalf("%s unexpected Algebra counts: %+v", label, alg)
		}
		if len(alg.Subareas) != 2 || alg.Subareas[0].Name != "Lie" || alg.Subareas[0].Decls != 4 || alg.Subareas[0].Megatheorems != 1 || alg.Subareas[0].Papers != 1 {
			t.Fatalf("%s unexpected Algebra subareas: %+v", label, alg.Subareas)
		}
		if len(atlas.Featured) != 2 {
			t.Fatalf("%s expected 2 featured megatheorems, got %d", label, len(atlas.Featured))
		}
		if len(atlas.Featured[0].Refs) == 0 || atlas.Featured[0].Refs[0].PaperID == "" {
			t.Fatalf("%s expected PaperID on featured ref: %+v", label, atlas.Featured[0].Refs)
		}

		// AreaDetail for Algebra (all subareas).
		algDetail, err := eng.AreaDetail("Algebra", "")
		if err != nil {
			t.Fatalf("%s AreaDetail(Algebra): %v", label, err)
		}
		if len(algDetail.Papers) != 2 {
			t.Fatalf("%s expected 2 Algebra papers, got %d", label, len(algDetail.Papers))
		}
		if algDetail.Papers[0].Authors != "Drinfeld" || algDetail.Papers[0].Decls != 4 || algDetail.Papers[0].Megatheorems != 1 {
			t.Fatalf("%s expected Drinfeld ranked first in Algebra papers, got %+v", label, algDetail.Papers)
		}
		if len(algDetail.Landmarks) != 2 {
			t.Fatalf("%s expected 2 Algebra landmark megatheorems, got %d", label, len(algDetail.Landmarks))
		}
		if len(algDetail.Landmarks[0].Refs) == 0 || algDetail.Landmarks[0].Refs[0].PaperID == "" {
			t.Fatalf("%s expected hydrated modrefs with PaperID on landmark: %+v", label, algDetail.Landmarks[0])
		}

		// AreaDetail for Algebra/Lie subarea filter.
		lieDetail, err := eng.AreaDetail("Algebra", "Lie")
		if err != nil {
			t.Fatalf("%s AreaDetail(Algebra, Lie): %v", label, err)
		}
		if len(lieDetail.Papers) != 1 || lieDetail.Papers[0].Authors != "Drinfeld" {
			t.Fatalf("%s expected 1 Drinfeld paper for Algebra/Lie, got %+v", label, lieDetail.Papers)
		}
		if len(lieDetail.Landmarks) != 1 || lieDetail.Landmarks[0].Short != "kac_roan_wakimoto_minimal_qhr" {
			t.Fatalf("%s expected 1 Lie megatheorem landmark, got %+v", label, lieDetail.Landmarks)
		}

		// AreaDetail for Topology (0 megatheorems -> falls back to carriers).
		topoDetail, err := eng.AreaDetail("Topology", "")
		if err != nil {
			t.Fatalf("%s AreaDetail(Topology): %v", label, err)
		}
		if len(topoDetail.Landmarks) != 1 || topoDetail.Landmarks[0].Short != "CompleteSpace" {
			t.Fatalf("%s expected carrier fallback for Topology landmarks, got %+v", label, topoDetail.Landmarks)
		}

		// PaperDetail for Drinfeld paper (sorted: megatheorem -> structure -> def -> theorem).
		drinfeldID := algDetail.Papers[0].ID
		paperDetail, err := eng.PaperDetail(drinfeldID, 20)
		if err != nil {
			t.Fatalf("%s PaperDetail(%s): %v", label, drinfeldID, err)
		}
		if paperDetail.Total != 4 || len(paperDetail.Decls) != 4 {
			t.Fatalf("%s expected 4 decls for Drinfeld paper, got total=%d len=%d", label, paperDetail.Total, len(paperDetail.Decls))
		}
		wantOrder := []string{
			"kac_roan_wakimoto_minimal_qhr",
			"LieBialgebra",
			"lieBracketHelper",
			"isCoboundary_of_isKilling",
		}
		for i, wantShort := range wantOrder {
			if paperDetail.Decls[i].Short != wantShort {
				t.Fatalf("%s PaperDetail decl[%d]=%q, want %q (full order: %+v)", label, i, paperDetail.Decls[i].Short, wantShort, paperDetail.Decls)
			}
		}

		// RandomMega deterministic pick with modrefs merged.
		rnd, err := eng.RandomMega("", 42)
		if err != nil {
			t.Fatalf("%s RandomMega: %v", label, err)
		}
		if rnd.TotalMegas != 2 || rnd.Decl == nil || !rnd.Decl.Mega {
			t.Fatalf("%s unexpected RandomMega result: %+v", label, rnd)
		}
		if len(rnd.Decl.Refs) == 0 || rnd.Decl.Refs[0].PaperID == "" {
			t.Fatalf("%s expected modrefs with PaperID on RandomMega decl: %+v", label, rnd.Decl)
		}

		// Search with Subarea filter.
		subSearch, err := eng.Search(SearchQuery{Area: "Algebra", Subarea: "Ring", Limit: 10})
		if err != nil {
			t.Fatalf("%s Search(Area=Algebra, Subarea=Ring): %v", label, err)
		}
		if subSearch.Total != 2 || len(subSearch.Hits) != 2 {
			t.Fatalf("%s expected 2 hits in Algebra/Ring, got total=%d hits=%d", label, subSearch.Total, len(subSearch.Hits))
		}
		for _, h := range subSearch.Hits {
			if h.Subarea != "Ring" {
				t.Fatalf("%s expected Subarea=Ring, got %+v", label, h)
			}
		}

		return atlas, algDetail, lieDetail, topoDetail, paperDetail, rnd, subSearch
	}

	lAtlas, lAlg, lLie, lTopo, lPaper, lRnd, lSub := verify("local", localEng)
	rAtlas, rAlg, rLie, rTopo, rPaper, rRnd, rSub := verify("remote", remoteEng)

	if !reflect.DeepEqual(lAtlas, rAtlas) {
		t.Fatalf("Atlas parity mismatch:\nlocal=%+v\nremote=%+v", lAtlas, rAtlas)
	}
	lAlg.ElapsedMS, rAlg.ElapsedMS = 0, 0
	if !reflect.DeepEqual(lAlg, rAlg) {
		t.Fatalf("AreaDetail(Algebra) parity mismatch:\nlocal=%+v\nremote=%+v", lAlg, rAlg)
	}
	lLie.ElapsedMS, rLie.ElapsedMS = 0, 0
	if !reflect.DeepEqual(lLie, rLie) {
		t.Fatalf("AreaDetail(Algebra, Lie) parity mismatch:\nlocal=%+v\nremote=%+v", lLie, rLie)
	}
	lTopo.ElapsedMS, rTopo.ElapsedMS = 0, 0
	if !reflect.DeepEqual(lTopo, rTopo) {
		t.Fatalf("AreaDetail(Topology) parity mismatch:\nlocal=%+v\nremote=%+v", lTopo, rTopo)
	}
	lPaper.ElapsedMS, rPaper.ElapsedMS = 0, 0
	if !reflect.DeepEqual(lPaper, rPaper) {
		t.Fatalf("PaperDetail parity mismatch:\nlocal=%+v\nremote=%+v", lPaper, rPaper)
	}
	lRnd.ElapsedMS, rRnd.ElapsedMS = 0, 0
	if !reflect.DeepEqual(lRnd, rRnd) {
		t.Fatalf("RandomMega parity mismatch:\nlocal=%+v\nremote=%+v", lRnd, rRnd)
	}
	lSub.ElapsedMs, rSub.ElapsedMs = 0, 0
	if !reflect.DeepEqual(lSub, rSub) {
		t.Fatalf("Search(Subarea) parity mismatch:\nlocal=%+v\nremote=%+v", lSub, rSub)
	}
}
