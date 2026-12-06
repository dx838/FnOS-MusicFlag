#!/bin/bash
# 重建 app/pyworker/vendor/：从 PyPI 安装官方轮子并按运行时需要裁剪。
# 用法（在本机开发环境执行，非设备端）：
#   bash setup_vendor.sh
# 可用环境变量覆盖默认值：
#   PYTHON=python3        执行 pip 的解释器
#   PYVER=3.12            目标 Python 版本（与 manifest 的 install_dep_apps=python312 对应）
#   PLATFORM=manylinux2014_x86_64   目标平台标签
# 依赖清单见同目录 requirements.txt（版本与 vendor 一致）。
set -euo pipefail
cd "$(dirname "$0")"

PYTHON="${PYTHON:-python3}"
PYVER="${PYVER:-3.12}"
PLATFORM="${PLATFORM:-manylinux2014_x86_64}"

echo "==> 清空 vendor/"
rm -rf vendor

echo "==> 安装官方轮子（requirements.txt）到 vendor/"
"$PYTHON" -m pip install --target vendor \
    --only-binary=:all: \
    --platform "$PLATFORM" \
    --platform manylinux_2_17_x86_64 \
    --platform manylinux_2_28_x86_64 \
    --python-version "$PYVER" \
    --implementation cp \
    -r requirements.txt

echo "==> 裁剪非运行时内容"
# onnxruntime：运行时只需包本体与 capi/（含 libonnxruntime_providers_shared.so），
# 以下子包是训练/量化/转换用的开发工具，worker.py 用不到（约省 9MB）
rm -rf vendor/onnxruntime/transformers \
       vendor/onnxruntime/quantization \
       vendor/onnxruntime/tools \
       vendor/onnxruntime/backend \
       vendor/onnxruntime/datasets
# pip --target 会把 entry-point 脚本落到 vendor/bin、数据文件落到 vendor/share，
# 运行时均用不到
rm -rf vendor/bin vendor/share
find vendor -name __pycache__ -type d -prune -exec rm -rf {} +

echo "==> 从 RECORD 移除已裁剪条目（保持清单与磁盘一致，便于逐字节校验）"
"$PYTHON" - <<'EOF'
import csv, os, glob
vendor = 'vendor'
for rec in glob.glob(os.path.join(vendor, '*.dist-info', 'RECORD')):
    rows = [r for r in csv.reader(open(rec, newline='', encoding='utf-8')) if r]
    kept = [r for r in rows if os.path.exists(os.path.join(vendor, r[0]))]
    with open(rec, 'w', newline='', encoding='utf-8') as f:
        csv.writer(f, lineterminator='\n').writerows(kept)
print('RECORD updated')
EOF

touch vendor/.gitkeep

echo "==> 校验 import"
"$PYTHON" - <<'EOF'
import sys
sys.path.insert(0, 'vendor')
import numpy, onnxruntime, mutagen
print('numpy', numpy.__version__, '| onnxruntime', onnxruntime.__version__, '| mutagen', mutagen.version_string)
EOF

echo "==> 完成：vendor 重建并裁剪完毕"
