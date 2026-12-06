#!/usr/bin/env python3
"""Export duclvQ/smad to ONNX with a fixed [1,80,400] log-mel input."""

import os
import sys

import torch
from transformers import AutoModelForAudioClassification

model_dir = sys.argv[1] if len(sys.argv) > 1 else "../models/svd"
out_path = sys.argv[2] if len(sys.argv) > 2 else os.path.join(model_dir, "model.onnx")

model = AutoModelForAudioClassification.from_pretrained(
    model_dir, trust_remote_code=True, local_files_only=True
).eval()
dummy = torch.zeros(1, 400, 80, dtype=torch.float32)
torch.onnx.export(
    model,
    (dummy,),
    out_path,
    input_names=["input_features"],
    output_names=["logits"],
    opset_version=17,
    do_constant_folding=True,
)
print(f"exported {out_path}")
