#!/usr/bin/env python3
"""Encode semantic_docs.jsonl with minishlab/potion-base-8M and export compact
int8 binary files (potion_vocab.bin + doc_vectors.bin) for treedb-index embed-import."""

import json
import pathlib
import struct
import sys
import time
import numpy as np
from model2vec import StaticModel


def main():
    if len(sys.argv) < 4:
        print("Usage: build_potion_vectors.py <semantic_docs.jsonl> <out_vocab.bin> <out_docs.bin> [model_id]", file=sys.stderr)
        sys.exit(2)

    docs_path = pathlib.Path(sys.argv[1])
    vocab_out = pathlib.Path(sys.argv[2])
    docs_out = pathlib.Path(sys.argv[3])
    model_id = sys.argv[4] if len(sys.argv) > 4 else "minishlab/potion-base-8M"

    t0 = time.perf_counter()
    model = StaticModel.from_pretrained(model_id)
    emb_mat = model.embedding  # (vocab, dims) float32
    _, dims = emb_mat.shape

    # Export clean lowercase single-word tokens for direct TreeDB vec:tok:<word> lookup
    vocab = model.tokenizer.get_vocab()
    word_entries = []
    for tok, idx in vocab.items():
        if not tok or tok.startswith("[") or tok.startswith("##"):
            continue
        w = tok.lower()
        if w != tok or len(w) < 2 or len(w) > 48:
            continue
        if not any(ch.isalnum() for ch in w):
            continue
        vec = emb_mat[idx]
        norm = float(np.linalg.norm(vec))
        if norm == 0.0:
            continue
        q8 = np.clip(np.round((vec / norm) * 127.0), -127, 127).astype(np.int8)
        word_entries.append((w.encode("utf-8"), q8.tobytes()))
    word_entries.sort(key=lambda x: x[0])

    with vocab_out.open("wb") as f:
        f.write(b"PVOC")
        f.write(struct.pack("<II", dims, len(word_entries)))
        for wb, vb in word_entries:
            f.write(struct.pack("<H", len(wb)))
            f.write(wb)
            f.write(vb)

    # Encode all semantic docs in batches
    ids = []
    texts = []
    with docs_path.open("r", encoding="utf-8") as f:
        for line in f:
            line = line.strip()
            if not line:
                continue
            obj = json.loads(line)
            ids.append(int(obj["id"]))
            texts.append(obj["text"])

    t1 = time.perf_counter()
    if texts:
        vecs = model.encode(texts)
        norms = np.linalg.norm(vecs, axis=1, keepdims=True)
        norms[norms == 0] = 1.0
        q8_docs = np.clip(np.round((vecs / norms) * 127.0), -127, 127).astype(np.int8)
    else:
        q8_docs = np.zeros((0, dims), dtype=np.int8)

    with docs_out.open("wb") as f:
        f.write(b"PDOC")
        f.write(struct.pack("<II", dims, len(ids)))
        for i, doc_id in enumerate(ids):
            f.write(struct.pack("<I", doc_id))
            f.write(q8_docs[i].tobytes())

    dt = time.perf_counter() - t0
    enc_dt = time.perf_counter() - t1
    print(
        f"[potion] model={model_id} dims={dims} vocab_tokens={len(word_entries):,} "
        f"docs={len(ids):,} encode={enc_dt:.2f}s total={dt:.2f}s "
        f"vocab_bin={vocab_out.stat().st_size/1048576:.2f}MiB docs_bin={docs_out.stat().st_size/1048576:.2f}MiB",
        file=sys.stderr,
    )


if __name__ == "__main__":
    main()
