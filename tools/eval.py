#!/usr/bin/env python3
"""Run the M1 baseline over example/eval/samples.csv through the local Worker."""

import csv
import json
import os
import socket
import sys
import uuid


def ask(sock_path, req):
    client = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    client.connect(sock_path)
    client.sendall((json.dumps(req, ensure_ascii=False) + "\n").encode("utf-8"))
    data = b""
    while b"\n" not in data:
        chunk = client.recv(65536)
        if not chunk:
            break
        data += chunk
    client.close()
    return json.loads(data.split(b"\n", 1)[0].decode("utf-8"))


def main():
    root = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
    sock_path = sys.argv[1] if len(sys.argv) > 1 else os.path.join(root, "var", "run", "musicclassify.sock")
    csv_path = sys.argv[2] if len(sys.argv) > 2 else os.path.join(os.path.dirname(root), "example", "eval", "samples.csv")
    with open(csv_path, newline="", encoding="utf-8") as fh:
        rows = list(csv.DictReader(fh))
    if not rows:
        print("评测集为空：请在 example/eval/samples.csv 中填写标注样本")
        return
    fields = ["music_type", "instrument", "mood", "language", "rhythm"]
    correct = {f: 0 for f in fields}
    for row in rows:
        resp = ask(sock_path, {
            "cmd": "classify",
            "req_id": str(uuid.uuid4()),
            "audio_path": row["audio_path"],
        })
        if not resp.get("ok"):
            print(f"FAIL {row['audio_path']}: {resp.get('error')}")
            continue
        for field in fields:
            expected = row.get("expected_" + field, "")
            if expected and resp.get(field) == expected:
                correct[field] += 1
        print(f"OK {row['audio_path']} -> {resp.get('music_type')} {resp.get('language') or resp.get('instrument')}")
    for field in fields:
        labeled = sum(1 for r in rows if r.get("expected_" + field))
        if labeled:
            print(f"{field}: {correct[field]}/{labeled} = {correct[field] / labeled:.2%}")


if __name__ == "__main__":
    main()
