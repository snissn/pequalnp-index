//go:build !(js && wasm)

package searchdb

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	DefaultPackFileName = "formal-papers-treedb.tar.gz"
	DefaultMaxPackMB    = 750
	MaxIndexDBBytes     = 128 << 20 // 128 MiB ceiling for browser Wasm heap
	maxUnpackedTotal    = 2 << 30   // 2 GiB unpacked ceiling for multi-lab index verify
)

type packEntry struct {
	absPath string
	relPath string
	size    int64
}

func remoteSegmentRelPath(relSlash string) (string, bool) {
	if !strings.HasSuffix(relSlash, ".log") {
		return "", false
	}
	trimmed := strings.TrimPrefix(relSlash, "maindb/")
	if strings.HasPrefix(trimmed, "value_vlog/") || strings.HasPrefix(trimmed, "leaf_vlog/") {
		return trimmed, true
	}
	return "", false
}

func writeTarGz(destPath string, entries []packEntry) (int64, string, error) {
	f, err := os.Create(destPath)
	if err != nil {
		return 0, "", fmt.Errorf("create archive %s: %w", destPath, err)
	}
	hasher := sha256.New()
	mw := io.MultiWriter(f, hasher)
	gz, err := gzip.NewWriterLevel(mw, gzip.BestCompression)
	if err != nil {
		_ = f.Close()
		return 0, "", err
	}
	tw := tar.NewWriter(gz)

	for _, e := range entries {
		hdr := &tar.Header{
			Name:     e.relPath,
			Mode:     0o644,
			Size:     e.size,
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			_ = f.Close()
			return 0, "", fmt.Errorf("write tar header %s: %w", e.relPath, err)
		}
		src, err := os.Open(e.absPath)
		if err != nil {
			_ = tw.Close()
			_ = gz.Close()
			_ = f.Close()
			return 0, "", fmt.Errorf("open %s: %w", e.relPath, err)
		}
		if _, err := io.Copy(tw, src); err != nil {
			_ = src.Close()
			_ = tw.Close()
			_ = gz.Close()
			_ = f.Close()
			return 0, "", fmt.Errorf("copy %s: %w", e.relPath, err)
		}
		_ = src.Close()
	}

	if err := tw.Close(); err != nil {
		_ = gz.Close()
		_ = f.Close()
		return 0, "", fmt.Errorf("close tar: %w", err)
	}
	if err := gz.Close(); err != nil {
		_ = f.Close()
		return 0, "", fmt.Errorf("close gzip: %w", err)
	}
	if err := f.Close(); err != nil {
		return 0, "", fmt.Errorf("close archive %s: %w", destPath, err)
	}

	st, err := os.Stat(destPath)
	if err != nil {
		return 0, "", err
	}
	return st.Size(), hex.EncodeToString(hasher.Sum(nil)), nil
}

func copyFileAndHash(srcPath, dstPath string) (int64, string, error) {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return 0, "", fmt.Errorf("create segment dir: %w", err)
	}
	src, err := os.Open(srcPath)
	if err != nil {
		return 0, "", fmt.Errorf("open segment %s: %w", srcPath, err)
	}
	defer src.Close()

	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, "", fmt.Errorf("create segment %s: %w", dstPath, err)
	}
	hasher := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(dst, hasher), src)
	closeErr := dst.Close()
	if copyErr != nil {
		return 0, "", fmt.Errorf("copy segment %s: %w", srcPath, copyErr)
	}
	if closeErr != nil {
		return 0, "", fmt.Errorf("close segment %s: %w", dstPath, closeErr)
	}
	return n, hex.EncodeToString(hasher.Sum(nil)), nil
}

// PackDir archives a closed TreeDB workDir into outDir/formal-papers-treedb.tar.gz
// (full offline pack), outDir/formal-papers-meta.tar.gz (index-local metadata pack
// excluding value_vlog/*.log and leaf_vlog/*.log), and outDir/segments/<path>
// (immutable value-log/leaf-log segments for HTTP Range lazy loading), writes
// manifest.json and SHA256SUMS, and enforces pack and index.db ceilings.
func PackDir(workDir, outDir string, manifest *Manifest, maxPackMB int) (*Manifest, error) {
	if maxPackMB <= 0 {
		maxPackMB = DefaultMaxPackMB
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, fmt.Errorf("create out dir: %w", err)
	}

	var entries []packEntry
	var indexDBBytes int64

	err := filepath.WalkDir(workDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		base := d.Name()
		if base == "LOCK" || strings.HasSuffix(base, ".lock") || strings.HasSuffix(base, ".tmp") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		// Skip empty/zero-byte transient files.
		if info.Size() == 0 {
			return nil
		}
		rel, err := filepath.Rel(workDir, path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		if base == "index.db" {
			indexDBBytes += info.Size()
		}
		entries = append(entries, packEntry{
			absPath: path,
			relPath: relSlash,
			size:    info.Size(),
		})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk work dir: %w", err)
	}
	if len(entries) == 0 {
		return nil, errors.New("no files found to pack in work dir")
	}
	if indexDBBytes > MaxIndexDBBytes {
		return nil, fmt.Errorf("index.db size %d bytes exceeds 64 MiB ceiling (%d bytes)", indexDBBytes, MaxIndexDBBytes)
	}

	sort.Slice(entries, func(i, j int) bool { return entries[i].relPath < entries[j].relPath })

	// 1. Write full pack (formal-papers-treedb.tar.gz) for GitHub Release / CLI offline use.
	packPath := filepath.Join(outDir, DefaultPackFileName)
	packSize, packSHA, err := writeTarGz(packPath, entries)
	if err != nil {
		return nil, err
	}
	maxPackBytes := int64(maxPackMB) << 20
	if packSize > maxPackBytes {
		_ = os.Remove(packPath)
		return nil, fmt.Errorf("pack size %d bytes exceeds --max-pack-mb=%d (%d bytes)", packSize, maxPackMB, maxPackBytes)
	}

	// 2. Partition into meta-pack entries and remote value-log/leaf-log segments.
	var metaEntries []packEntry
	type remoteEntry struct {
		entry   packEntry
		segPath string
	}
	var remoteEntries []remoteEntry
	for _, e := range entries {
		if segPath, ok := remoteSegmentRelPath(e.relPath); ok {
			remoteEntries = append(remoteEntries, remoteEntry{entry: e, segPath: segPath})
		} else {
			metaEntries = append(metaEntries, e)
		}
	}

	// 3. Write meta pack (formal-papers-meta.tar.gz) containing all non-segment files.
	var metaSize int64
	var metaSHA string
	if len(metaEntries) > 0 {
		metaPath := filepath.Join(outDir, DefaultMetaFileName)
		metaSize, metaSHA, err = writeTarGz(metaPath, metaEntries)
		if err != nil {
			return nil, err
		}
	}

	// 4. Copy excluded value_vlog/*.log and leaf_vlog/*.log files into outDir/segments/.
	segmentsRoot := filepath.Join(outDir, "segments")
	if err := os.RemoveAll(segmentsRoot); err != nil {
		return nil, fmt.Errorf("clean segments dir: %w", err)
	}
	var remoteSegs []RemoteSegmentMeta
	if len(remoteEntries) > 0 {
		remoteSegs = make([]RemoteSegmentMeta, 0, len(remoteEntries))
		for _, re := range remoteEntries {
			dst := filepath.Join(segmentsRoot, filepath.FromSlash(re.segPath))
			n, segSHA, err := copyFileAndHash(re.entry.absPath, dst)
			if err != nil {
				return nil, err
			}
			blocks := int((n + DefaultRangeBlockSize - 1) / DefaultRangeBlockSize)
			remoteSegs = append(remoteSegs, RemoteSegmentMeta{
				Path:   re.segPath,
				URL:    "./release/segments/" + re.segPath,
				Size:   n,
				Blocks: blocks,
				SHA256: segSHA,
			})
		}
	}

	outManifest := *manifest
	outManifest.PackFile = DefaultPackFileName
	outManifest.PackBytes = packSize
	outManifest.PackSHA256 = packSHA
	if metaSHA != "" {
		outManifest.MetaFile = DefaultMetaFileName
		outManifest.MetaBytes = metaSize
		outManifest.MetaSHA256 = metaSHA
	}
	outManifest.BlockSize = DefaultRangeBlockSize
	outManifest.RemoteSegments = remoteSegs
	outManifest.IndexDBBytes = indexDBBytes

	manifestJSON, err := json.MarshalIndent(&outManifest, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal manifest.json: %w", err)
	}
	manifestJSON = append(manifestJSON, '\n')
	manifestPath := filepath.Join(outDir, "manifest.json")
	if err := os.WriteFile(manifestPath, manifestJSON, 0o644); err != nil {
		return nil, fmt.Errorf("write manifest.json: %w", err)
	}

	mSum := sha256.Sum256(manifestJSON)
	var sums strings.Builder
	fmt.Fprintf(&sums, "%s  %s\n", packSHA, DefaultPackFileName)
	if metaSHA != "" {
		fmt.Fprintf(&sums, "%s  %s\n", metaSHA, DefaultMetaFileName)
	}
	fmt.Fprintf(&sums, "%s  manifest.json\n", hex.EncodeToString(mSum[:]))
	for _, seg := range remoteSegs {
		fmt.Fprintf(&sums, "%s  segments/%s\n", seg.SHA256, seg.Path)
	}
	if err := os.WriteFile(filepath.Join(outDir, "SHA256SUMS"), []byte(sums.String()), 0o644); err != nil {
		return nil, fmt.Errorf("write SHA256SUMS: %w", err)
	}

	return &outManifest, nil
}

// UnpackTarGz extracts packPath into destDir, failing closed on path traversal,
// symlinks/special files, corrupt gzip/tar streams, or exceeded pack-size budgets.
func UnpackTarGz(packPath, destDir string, maxPackMB int) error {
	st, err := os.Stat(packPath)
	if err != nil {
		return err
	}
	if maxPackMB > 0 && st.Size() > int64(maxPackMB)<<20 {
		return fmt.Errorf("pack size %d bytes exceeds max %d MiB", st.Size(), maxPackMB)
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return err
	}
	absDest, err := filepath.Abs(destDir)
	if err != nil {
		return err
	}

	f, err := os.Open(packPath)
	if err != nil {
		return err
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("invalid gzip archive: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	var totalWritten int64
	var indexDBBytes int64
	fileCount := 0

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("corrupt tar archive: %w", err)
		}
		name := hdr.Name
		if name == "" || strings.HasPrefix(name, "/") || strings.HasPrefix(name, "\\") {
			return fmt.Errorf("illegal absolute tar path: %q", name)
		}
		clean := filepath.Clean(filepath.FromSlash(name))
		if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) || filepath.IsAbs(clean) {
			return fmt.Errorf("path traversal rejected: %q", name)
		}
		target := filepath.Join(absDest, clean)
		relCheck, err := filepath.Rel(absDest, target)
		if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(os.PathSeparator)) {
			return fmt.Errorf("path escapes destination: %q", name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if hdr.Size < 0 {
				return fmt.Errorf("negative file size for %q", name)
			}
			totalWritten += hdr.Size
			if totalWritten > maxUnpackedTotal {
				return fmt.Errorf("unpacked archive exceeds safety limit (%d bytes)", maxUnpackedTotal)
			}
			if filepath.Base(clean) == "index.db" {
				indexDBBytes += hdr.Size
				if indexDBBytes > MaxIndexDBBytes {
					return fmt.Errorf("unpacked index.db %d bytes exceeds 64 MiB ceiling", indexDBBytes)
				}
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return err
			}
			n, copyErr := io.Copy(out, io.LimitReader(tr, hdr.Size+1))
			closeErr := out.Close()
			if copyErr != nil {
				return fmt.Errorf("extract %q: %w", name, copyErr)
			}
			if closeErr != nil {
				return fmt.Errorf("close %q: %w", name, closeErr)
			}
			if n != hdr.Size {
				return fmt.Errorf("size mismatch extracting %q: wrote %d, header %d", name, n, hdr.Size)
			}
			fileCount++
		default:
			return fmt.Errorf("unsupported tar entry type %d for %q", hdr.Typeflag, name)
		}
	}
	if fileCount == 0 {
		return errors.New("tar archive contained no regular files")
	}
	return nil
}
