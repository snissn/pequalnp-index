package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/snissn/pequalnp-index/tools/internal/searchdb"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "build":
		err = runBuild(os.Args[2:])
	case "verify":
		err = runVerify(os.Args[2:])
	case "query":
		err = runQuery(os.Args[2:])
	case "-h", "--help", "help":
		usage()
		return
	default:
		err = fmt.Errorf("unknown subcommand %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "treedb-index: %v\n", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `Usage:
  treedb-index build  --repo <dir> --out <dir> [--work-dir <dir>] [--commit <sha>] [--max-pack-mb 95]
  treedb-index verify --pack <tar.gz> [--max-pack-mb 95]
  treedb-index query  --pack <tar.gz> [--q <query>] [--area <area>] [--kind <kind>] [--mega] [--carriers] [--sort relevance|name|area] [--limit 25]`)
}

func runBuild(args []string) error {
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	repoDir := fs.String("repo", ".", "path to single formal-papers repository root")
	sourcesJSON := fs.String("sources-json", "", "path to JSON array of multi-repo SourceSpec entries")
	outDir := fs.String("out", "", "output directory for formal-papers-treedb.tar.gz, manifest.json, SHA256SUMS")
	workDir := fs.String("work-dir", "", "optional scratch work directory for TreeDB (defaults to temp dir)")
	commitSHA := fs.String("commit", "", "git commit SHA to stamp in manifest")
	maxPackMB := fs.Int("max-pack-mb", searchdb.DefaultMaxPackMB, "maximum compressed pack size in MiB")
	maxDeclsPerFile := fs.Int("max-decls-per-file", 0, "optional cap on declarations indexed per file (0 = unlimited; landmarks always kept)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *outDir == "" {
		return errors.New("--out is required")
	}

	scratch := *workDir
	cleanup := false
	if scratch == "" {
		tmp, err := os.MkdirTemp("", "treedb-index-build-*")
		if err != nil {
			return err
		}
		scratch = tmp
		cleanup = true
	}
	if cleanup {
		defer func() { _ = os.RemoveAll(scratch) }()
	}

	var sources []searchdb.SourceSpec
	if *sourcesJSON != "" {
		raw, err := os.ReadFile(*sourcesJSON)
		if err != nil {
			return fmt.Errorf("read --sources-json: %w", err)
		}
		if err := json.Unmarshal(raw, &sources); err != nil {
			return fmt.Errorf("parse --sources-json: %w", err)
		}
	}

	start := time.Now()
	manifest, err := searchdb.BuildIndex(searchdb.BuildOptions{
		RepoDir:         *repoDir,
		Sources:         sources,
		WorkDir:         scratch,
		CommitSHA:       *commitSHA,
		MaxDeclsPerFile: *maxDeclsPerFile,
	})
	if err != nil {
		return err
	}
	packed, err := searchdb.PackDir(scratch, *outDir, manifest, *maxPackMB)
	if err != nil {
		return err
	}

	fmt.Fprintf(os.Stderr, "built %s in %s: files=%d decls=%d mega=%d annotated=%d index.db=%dB pack=%dB (%.2f MiB)\n",
		filepath.Join(*outDir, packed.PackFile),
		time.Since(start).Round(time.Millisecond),
		packed.TotalFiles,
		packed.TotalDecls,
		packed.MegatheoremCount,
		packed.AnnotatedCount,
		packed.IndexDBBytes,
		packed.PackBytes,
		float64(packed.PackBytes)/(1024*1024),
	)
	return nil
}

func runVerify(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	packPath := fs.String("pack", "", "path to formal-papers-treedb.tar.gz")
	maxPackMB := fs.Int("max-pack-mb", searchdb.DefaultMaxPackMB, "maximum compressed pack size in MiB")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *packPath == "" {
		return errors.New("--pack is required")
	}

	tmp, err := os.MkdirTemp("", "treedb-index-verify-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	if err := searchdb.UnpackTarGz(*packPath, tmp, *maxPackMB); err != nil {
		return fmt.Errorf("unpack failed: %w", err)
	}
	eng, err := searchdb.OpenEngine(tmp)
	if err != nil {
		return fmt.Errorf("open read-only TreeDB failed: %w", err)
	}
	defer func() { _ = eng.Close() }()

	stats := eng.Stats()
	if stats.Manifest.TotalDecls == 0 {
		return errors.New("verified pack has 0 declarations")
	}
	browse, err := eng.Search(searchdb.SearchQuery{Limit: 5})
	if err != nil {
		return fmt.Errorf("browse sanity query failed: %w", err)
	}
	if len(browse.Hits) == 0 {
		return errors.New("browse sanity query returned 0 hits")
	}

	// Run a targeted query using the first hit's short name.
	sampleQ := browse.Hits[0].Short
	qRes, err := eng.Search(searchdb.SearchQuery{Q: sampleQ, Limit: 5})
	if err != nil {
		return fmt.Errorf("sample query %q failed: %w", sampleQ, err)
	}
	if qRes.Total == 0 {
		return fmt.Errorf("sample query %q returned 0 hits", sampleQ)
	}

	fmt.Fprintf(os.Stdout, "OK: pack=%s files=%d decls=%d mega=%d annotated=%d browse=%.2fms sample(%q)=%d hits in %.2fms\n",
		*packPath,
		stats.Manifest.TotalFiles,
		stats.Manifest.TotalDecls,
		stats.Manifest.MegatheoremCount,
		stats.Manifest.AnnotatedCount,
		browse.ElapsedMs,
		sampleQ,
		qRes.Total,
		qRes.ElapsedMs,
	)
	return nil
}

func runQuery(args []string) error {
	fs := flag.NewFlagSet("query", flag.ContinueOnError)
	packPath := fs.String("pack", "", "path to formal-papers-treedb.tar.gz")
	q := fs.String("q", "", "search query string")
	area := fs.String("area", "", "filter by area")
	kind := fs.String("kind", "", "filter by kind")
	megaOnly := fs.Bool("mega", false, "filter to megatheorems")
	carriersOnly := fs.Bool("carriers", false, "filter to carrier declarations")
	sortMode := fs.String("sort", "relevance", "sort order: relevance|name|area")
	limit := fs.Int("limit", searchdb.DefaultSearchLimit, "maximum hits to return")
	offset := fs.Int("offset", 0, "pagination offset")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *packPath == "" {
		return errors.New("--pack is required")
	}

	tmp, err := os.MkdirTemp("", "treedb-index-query-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	if err := searchdb.UnpackTarGz(*packPath, tmp, 0); err != nil {
		return fmt.Errorf("unpack failed: %w", err)
	}
	eng, err := searchdb.OpenEngine(tmp)
	if err != nil {
		return fmt.Errorf("open TreeDB: %w", err)
	}
	defer func() { _ = eng.Close() }()

	res, err := eng.Search(searchdb.SearchQuery{
		Q:            *q,
		Area:         *area,
		Kind:         *kind,
		MegaOnly:     *megaOnly,
		CarriersOnly: *carriersOnly,
		Sort:         *sortMode,
		Limit:        *limit,
		Offset:       *offset,
	})
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(res)
}
