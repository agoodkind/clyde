#!/usr/bin/env python3
from __future__ import annotations

import json
import sys
import time
from pathlib import Path

import numpy as np
import onnxruntime as ort
from tokenizers import Tokenizer

PREFIX = "Represent this query for searching relevant code: "
ROOT = Path(sys.argv[1])
DOCUMENTS, QUERIES = json.loads((ROOT / "fixture.json").read_text())
TOKENIZER = Tokenizer.from_file(str(ROOT / "tokenizer.json"))
TOKENIZER.enable_padding()
OPTIONS = ort.SessionOptions()
OPTIONS.intra_op_num_threads = 10
SESSION = ort.InferenceSession(str(ROOT / "model.onnx"), OPTIONS, providers=["CPUExecutionProvider"])


def encode(texts: list[str]) -> np.ndarray:
    batches = []
    for i in range(0, len(texts), 32):
        tokens = TOKENIZER.encode_batch(texts[i:i+32])
        feeds = {
            "input_ids": np.array([token.ids for token in tokens], dtype=np.int64),
            "attention_mask": np.array([token.attention_mask for token in tokens], dtype=np.int64),
            "token_type_ids": np.array([token.type_ids for token in tokens], dtype=np.int64),
        }
        vectors = SESSION.run(None, feeds)[0][:, 0, :]
        batches.append(vectors / np.linalg.norm(vectors, axis=1, keepdims=True))
    return np.concatenate(batches)


encode(DOCUMENTS[:1])
START = time.perf_counter()
VECTORS = encode(DOCUMENTS)
print("seconds", time.perf_counter() - START)
SCORES = encode([PREFIX + query for query in QUERIES]) @ VECTORS.T
RANKS = np.argsort(np.argsort(-SCORES, kind="stable")).diagonal() + 1
print("hits", (RANKS <= 5).sum(), "MRR", np.mean(1 / RANKS),
      "NDCG10", np.mean((RANKS <= 10) / np.log2(1 + RANKS)))
