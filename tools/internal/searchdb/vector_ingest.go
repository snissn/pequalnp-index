//go:build !(js && wasm)

package searchdb

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"

	treedb "github.com/snissn/gomap/TreeDB"
)

// SemanticDoc is written to semantic_docs.jsonl during BuildIndex so an
// external fast embedder (e.g. scripts/build_potion_vectors.py) can compute
// int8 vectors for high-signal mathematical records.
type SemanticDoc struct {
	ID   uint32 `json:"id"`
	Text string `json:"text"`
}

// IngestPotionVectors imports binary vocab + document int8 vectors produced by
// scripts/build_potion_vectors.py into an existing writable TreeDB directory
// (before PackDir).
//
// vocabBin format:
//   [4B magic "PVOC"][4B dims u32le][4B count u32le]
//   repeated count times: [2B tokLen u16le][tok bytes][dims bytes int8]
//
// docsBin format:
//   [4B magic "PDOC"][4B dims u32le][4B count u32le]
//   repeated count times: [4B docID u32le][dims bytes int8]
func IngestPotionVectors(workDir, vocabBinPath, docsBinPath, modelName string) (*VectorMeta, error) {
	db, err := OpenForBuild(workDir)
	if err != nil {
		return nil, fmt.Errorf("open treedb for vector ingest: %w", err)
	}
	defer func() { _ = db.Close() }()

	batch := db.NewBatch()
	inBatch := 0
	const batchSize = 2048
	flush := func() error {
		if inBatch == 0 {
			return nil
		}
		if err := batch.Write(); err != nil {
			return err
		}
		if err := batch.Close(); err != nil {
			return err
		}
		batch = db.NewBatch()
		inBatch = 0
		return nil
	}

	// 1. Ingest token embeddings (vec:tok:<word>)
	vf, err := os.Open(vocabBinPath)
	if err != nil {
		_ = batch.Close()
		return nil, fmt.Errorf("open vocab bin: %w", err)
	}
	vr := bufio.NewReaderSize(vf, 256<<10)
	var vhdr [12]byte
	if _, err := io.ReadFull(vr, vhdr[:]); err != nil {
		_ = vf.Close()
		_ = batch.Close()
		return nil, fmt.Errorf("read vocab header: %w", err)
	}
	if string(vhdr[0:4]) != "PVOC" {
		_ = vf.Close()
		_ = batch.Close()
		return nil, fmt.Errorf("invalid vocab magic %q", string(vhdr[0:4]))
	}
	dims := int(binary.LittleEndian.Uint32(vhdr[4:8]))
	vcount := int(binary.LittleEndian.Uint32(vhdr[8:12]))
	vecBuf := make([]byte, dims)
	var lenBuf [2]byte
	for i := 0; i < vcount; i++ {
		if _, err := io.ReadFull(vr, lenBuf[:]); err != nil {
			_ = vf.Close()
			_ = batch.Close()
			return nil, fmt.Errorf("read vocab tok len %d: %w", i, err)
		}
		tlen := int(binary.LittleEndian.Uint16(lenBuf[:]))
		tbuf := make([]byte, tlen)
		if _, err := io.ReadFull(vr, tbuf); err != nil {
			_ = vf.Close()
			_ = batch.Close()
			return nil, fmt.Errorf("read vocab tok %d: %w", i, err)
		}
		if _, err := io.ReadFull(vr, vecBuf); err != nil {
			_ = vf.Close()
			_ = batch.Close()
			return nil, fmt.Errorf("read vocab vec %d: %w", i, err)
		}
		valCopy := append([]byte(nil), vecBuf...)
		if err := batch.Set(KeyVecTok(string(tbuf)), valCopy); err != nil {
			_ = vf.Close()
			_ = batch.Close()
			return nil, err
		}
		inBatch++
		if inBatch >= batchSize {
			if err := flush(); err != nil {
				_ = vf.Close()
				return nil, err
			}
		}
	}
	_ = vf.Close()

	// 2. Ingest packed document vector chunks (vec:chunk:<uint32be>)
	df, err := os.Open(docsBinPath)
	if err != nil {
		_ = batch.Close()
		return nil, fmt.Errorf("open docs bin: %w", err)
	}
	dr := bufio.NewReaderSize(df, 256<<10)
	var dhdr [12]byte
	if _, err := io.ReadFull(dr, dhdr[:]); err != nil {
		_ = df.Close()
		_ = batch.Close()
		return nil, fmt.Errorf("read docs header: %w", err)
	}
	if string(dhdr[0:4]) != "PDOC" {
		_ = df.Close()
		_ = batch.Close()
		return nil, fmt.Errorf("invalid docs magic %q", string(dhdr[0:4]))
	}
	ddims := int(binary.LittleEndian.Uint32(dhdr[4:8]))
	dcount := int(binary.LittleEndian.Uint32(dhdr[8:12]))
	if ddims != dims {
		_ = df.Close()
		_ = batch.Close()
		return nil, fmt.Errorf("dims mismatch: vocab=%d docs=%d", dims, ddims)
	}

	recSize := 4 + dims
	chunkBuf := make([]byte, 0, vecChunkSize*recSize)
	recBuf := make([]byte, recSize)
	var chunkID uint32
	flushChunk := func() error {
		if len(chunkBuf) == 0 {
			return nil
		}
		cp := append([]byte(nil), chunkBuf...)
		if err := batch.Set(KeyVecChunk(chunkID), cp); err != nil {
			return err
		}
		chunkID++
		chunkBuf = chunkBuf[:0]
		inBatch++
		if inBatch >= batchSize {
			return flush()
		}
		return nil
	}

	for i := 0; i < dcount; i++ {
		if _, err := io.ReadFull(dr, recBuf); err != nil {
			_ = df.Close()
			_ = batch.Close()
			return nil, fmt.Errorf("read doc vec %d: %w", i, err)
		}
		chunkBuf = append(chunkBuf, recBuf...)
		if len(chunkBuf) >= vecChunkSize*recSize {
			if err := flushChunk(); err != nil {
				_ = df.Close()
				_ = batch.Close()
				return nil, err
			}
		}
	}
	_ = df.Close()
	if err := flushChunk(); err != nil {
		_ = batch.Close()
		return nil, err
	}

	meta := &VectorMeta{
		Model:     modelName,
		Dims:      dims,
		Count:     dcount,
		ChunkSize: vecChunkSize,
		Chunks:    int(chunkID),
	}
	metaBytes, err := json.Marshal(meta)
	if err != nil {
		_ = batch.Close()
		return nil, err
	}
	if err := batch.Set(KeyVecMeta, metaBytes); err != nil {
		_ = batch.Close()
		return nil, err
	}
	inBatch++
	if err := flush(); err != nil {
		return nil, err
	}
	if err := batch.Close(); err != nil {
		return nil, err
	}
	if err := db.Checkpoint(); err != nil {
		return nil, fmt.Errorf("checkpoint after vector ingest: %w", err)
	}
	return meta, nil
}

var _ *treedb.DB
