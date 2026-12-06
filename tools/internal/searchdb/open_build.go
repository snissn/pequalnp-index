//go:build !(js && wasm)

package searchdb

import (
	"context"
	"os"
	"path/filepath"

	treedb "github.com/snissn/gomap/TreeDB"
	backenddb "github.com/snissn/gomap/TreeDB/db"
)

const buildValueLogMaxSegmentBytes int64 = 32 << 20 // 32 MiB

// OpenForBuild opens a writable TreeDB configured for compact packing:
// WAL-off relaxed profile with ValueLog.PointerThreshold=64 so index.db stays
// tiny in browser Wasm heap while values are compressed in <= 32 MiB segments
// under value_vlog/ and leaf_vlog/.
func OpenForBuild(dir string) (*treedb.DB, error) {
	opts := treedb.OptionsFor(treedb.ProfileNoWALFast, dir)
	opts.ValueLog.PointerThreshold = 64
	opts.ValueLog.Generational.Policy = treedb.ValueLogGenerationHotWarmCold
	opts.ValueLog.Generational.HotSegmentTargetBytes = buildValueLogMaxSegmentBytes
	opts.ValueLog.Generational.WarmSegmentTargetBytes = buildValueLogMaxSegmentBytes
	opts.ValueLog.Generational.ColdSegmentTargetBytes = buildValueLogMaxSegmentBytes
	opts.ValueLog.Generational.LeafSegmentTargetBytes = buildValueLogMaxSegmentBytes
	return treedb.Open(opts)
}

// RebindExtractedSnapshot rewrites durable-root physical file identities in an
// extracted TreeDB snapshot directory so full TreeDB.Open(ReadOnly:true)
// accepts relocated files.
func RebindExtractedSnapshot(dir string) error {
	mainDir := filepath.Join(dir, "maindb")
	if _, err := os.Stat(filepath.Join(mainDir, "index.db")); err == nil {
		return backenddb.RebindDurableRootSnapshotLayoutV1(mainDir, dir)
	}
	if _, err := os.Stat(filepath.Join(dir, "index.db")); err == nil {
		return backenddb.RebindDurableRootSnapshotV1(dir)
	}
	return nil
}

// RebindExtractedSnapshotWithRemote rewrites durable-root physical file
// identities for local files while leaving remote value-log and leaf-log
// segment entries untouched.
func RebindExtractedSnapshotWithRemote(dir string, remotePaths map[string]struct{}) error {
	mainDir := filepath.Join(dir, "maindb")
	if _, err := os.Stat(filepath.Join(mainDir, "index.db")); err == nil {
		return backenddb.RebindDurableRootSnapshotLayoutWithRemotePathsV1(context.Background(), mainDir, dir, remotePaths)
	}
	if _, err := os.Stat(filepath.Join(dir, "index.db")); err == nil {
		return backenddb.RebindDurableRootSnapshotLayoutWithRemotePathsV1(context.Background(), dir, "", remotePaths)
	}
	return nil
}
