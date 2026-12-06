#!/bin/bash
# 一键编译：Go 服务器 -> MusicFlag/app/server/musicflag-server，再用 fnpack 打包 fpk（带签名校验）
set -euo pipefail

cd "$(dirname "$0")"

# 目标平台：x86（与 manifest platform=x86 一致），静态链接
export GOOS=linux
export GOARCH=amd64
export CGO_ENABLED=0

KEY=developer.key
CRT=developer.crt
FPK=MusicFlag/MusicFlag.fpk

# 签名材料必须就位：fnpack build 在签名失败时会“假成功”（退出码仍为 0），
# 所以这里先做前置校验，避免后续静默产出未签名包。
if [[ ! -f "$KEY" || ! -f "$CRT" ]]; then
  echo "错误: 缺少签名材料 $KEY 或 $CRT" >&2
  exit 1
fi

echo "==> 编译服务器 app/server/musicflag-server"
( cd MusicFlag && go build -trimpath -ldflags "-s -w" -o app/server/musicflag-server ./src/server/cmd )

# cmd 生命周期脚本必须有执行位，否则安装回滚（见 build_fpk.sh 注释）
chmod +x MusicFlag/cmd/*

# 打包前清理垃圾文件，减小 fpk 体积
find MusicFlag/app -name '__pycache__' -type d -prune -exec rm -rf {} +
find MusicFlag/app -name '.DS_Store' -delete

# 模型不随包发布：源文件在仓库根目录 models/，由 build_models.sh 生成独立分包。
# 若模型目录被放回打包根目录，fnpack 会把它打进 fpk，这里直接失败避免包体回涨。
if [[ -e MusicFlag/app/pyworker/models ]]; then
  echo "错误: MusicFlag/app/pyworker/models 不应存在，模型请放在仓库根目录 models/ 并用 build_models.sh 发布" >&2
  exit 1
fi

echo "==> fnpack 导入开发者证书"
# 导入到全局证书库（fnpack cert status 依赖它）。即便缺失，下面的 build 也会通过 --key/--cert 直接签名。
( cd MusicFlag && ../fnpack cert import -key ../"$KEY" -crt ../"$CRT" )

echo "==> fnpack 打包（签名）"
# 关键：fnpack build 在“证书未配置/签名失败”时会打印 "Packing failed" 但退出码仍为 0，
# set -e 无法拦截。因此显式传 --key/--cert 确保用仓库内密钥签名，
# 并在构建后强校验产物是否真的带签名，杜绝“假成功”。
BUILD_LOG="$(mktemp)"
trap 'rm -f "$BUILD_LOG"' EXIT
( cd MusicFlag && ../fnpack build --key ../"$KEY" --cert ../"$CRT" 2>&1 ) | tee "$BUILD_LOG"

if grep -qi "Packing failed" "$BUILD_LOG" || ! grep -qi "Packing successfully" "$BUILD_LOG"; then
  echo "错误: fnpack build 未成功完成" >&2
  exit 1
fi

# 强校验：产物必须存在且包含 META-INF/signature.json，否则视为未正确签名
if [[ ! -f "$FPK" ]]; then
  echo "错误: 未生成产物 $FPK" >&2
  exit 1
fi
if ! tar -tf "$FPK" 2>/dev/null | grep -q 'META-INF/signature.json'; then
  echo "错误: 产物 $FPK 未正确签名（缺少 META-INF/signature.json）" >&2
  exit 1
fi

echo "==> 签名校验通过: $FPK"
echo "==> 完成"
