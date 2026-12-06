package searchdb

import (
	"github.com/snissn/gomap/TreeDB/readonly"
)

// OpenReadOnly opens a compacted TreeDB database in minimal read-only mode
// (both native and GOOS=js GOARCH=wasm) without linking write/WAL/caching code.
func OpenReadOnly(dir string) (*readonly.DB, error) {
	return readonly.Open(readonly.Options{
		Dir: dir,
	})
}

// OpenReadOnlyRemote opens a compacted TreeDB database in minimal read-only
// mode using local index metadata and remote io.ReaderAt-backed value-log /
// leaf-log segments.
func OpenReadOnlyRemote(dir string, remoteSegs []readonly.RemoteSegment) (*readonly.DB, error) {
	return readonly.Open(readonly.Options{
		Dir:            dir,
		RemoteSegments: remoteSegs,
	})
}

// OpenEngineReadOnlyRemote opens dir in read-only remote-segment mode and
// initializes an Engine.
func OpenEngineReadOnlyRemote(dir string, remoteSegs []readonly.RemoteSegment) (*Engine, error) {
	db, err := OpenReadOnlyRemote(dir, remoteSegs)
	if err != nil {
		return nil, err
	}
	eng, err := NewEngine(db)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return eng, nil
}
