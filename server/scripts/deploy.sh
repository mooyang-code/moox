#!/bin/bash

# Moox Server 发布脚本 - 支持多平台部署

# 配置变量
# 获取脚本所在目录的父目录（项目根目录）
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
PROJECT_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
RELEASE_BASE_DIR="$PROJECT_DIR/release"
PROJECT_NAME="moox-server"
REMOTE_SERVER=""
REMOTE_DIR=""
PLATFORM=""

# 颜色定义
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
BLUE='\033[0;34m'
NC='\033[0m' # No Color

# 打印带颜色的消息
print_success() {
    echo -e "${GREEN}[SUCCESS]${NC} $1"
}

print_error() {
    echo -e "${RED}[ERROR]${NC} $1"
}

print_info() {
    echo -e "${YELLOW}[INFO]${NC} $1"
}

print_usage() {
    echo -e "${BLUE}使用方法:${NC}"
    echo "  $0 <远程服务器地址> [平台]"
    echo ""
    echo "参数说明:"
    echo "  远程服务器地址: user@host 格式"
    echo "  平台: linux, darwin/macos (可选，不指定则自动检测)"
    echo ""
    echo "示例:"
    echo "  $0 user@192.168.1.100          # 自动检测远程平台"
    echo "  $0 user@192.168.1.100 linux    # 部署Linux版本"
    echo "  $0 user@192.168.1.100 darwin   # 部署macOS版本"
}

# 检测远程系统平台
detect_remote_platform() {
    local remote=$1
    
    # 使用uname命令检测远程系统
    local remote_os=$(ssh "$remote" "uname -s 2>/dev/null" | tr '[:upper:]' '[:lower:]')
    
    case "$remote_os" in
        "linux")
            echo "linux"
            ;;
        "darwin")
            echo "darwin"
            ;;
        *)
            >&2 echo "无法检测远程系统平台或不支持的平台: $remote_os"
            exit 1
            ;;
    esac
}

# 检查必要参数
if [ -z "$1" ]; then
    print_error "缺少必要参数"
    print_usage
    exit 1
fi

REMOTE_SERVER="$1"

# 从服务器地址中提取用户名
REMOTE_USER=$(echo "$REMOTE_SERVER" | cut -d'@' -f1)
if [ -z "$REMOTE_USER" ] || [ "$REMOTE_USER" = "$REMOTE_SERVER" ]; then
    print_error "无效的服务器地址格式，请使用 user@host 格式"
    exit 1
fi

# 设置远程部署目录
REMOTE_DIR="~/moox/server"
REMOTE_DATA_DIR="~/moox/data"

# 处理平台参数
if [ -n "$2" ]; then
    # 用户指定了平台
    case "$2" in
        "linux"|"darwin"|"macos")
            PLATFORM="$2"
            if [ "$PLATFORM" = "macos" ]; then
                PLATFORM="darwin"
            fi
            ;;
        *)
            print_error "不支持的平台: $2"
            print_info "支持的平台: linux, darwin, macos"
            exit 1
            ;;
    esac
    print_info "使用指定平台: $PLATFORM"
else
    # 自动检测远程平台
    print_info "检测远程系统平台..."
    PLATFORM=$(detect_remote_platform "$REMOTE_SERVER")
    print_success "检测到远程平台: $PLATFORM"
fi

# 构建平台特定的release目录
RELEASE_DIR="$RELEASE_BASE_DIR/$PLATFORM"
ZIP_FILE="${PROJECT_NAME}-${PLATFORM}.zip"

# 检查release目录是否存在
if [ ! -d "$RELEASE_DIR" ]; then
    print_error "平台 $PLATFORM 的 release 目录不存在: $RELEASE_DIR"
    print_info "请先运行 make build-$PLATFORM 构建该平台的二进制文件"
    exit 1
fi

print_info "准备部署 $PLATFORM 平台版本"
print_info "源目录: $RELEASE_DIR"
print_info "目标服务器: $REMOTE_SERVER"
print_info "目标目录: $REMOTE_DIR"

# 切换到release目录的父目录
cd "$RELEASE_BASE_DIR" || exit 1

# 创建临时目录
TEMP_DIR=$(mktemp -d)
print_info "创建临时目录: $TEMP_DIR"

# 复制文件到临时目录（保持目录名为平台名）
cp -r "$PLATFORM" "$TEMP_DIR/server"

# 切换到临时目录
cd "$TEMP_DIR" || exit 1

# 压缩目录（排除log和data文件夹）
print_info "开始压缩 server 目录（排除 log 和 data 文件夹）..."
if zip -r "$ZIP_FILE" "server" -x "server/log/*" "server/data/*" > /dev/null 2>&1; then
    print_success "压缩完成: $ZIP_FILE"
    print_info "压缩文件大小: $(du -h "$ZIP_FILE" | cut -f1)"
    # 将压缩文件移回release目录
    mv "$ZIP_FILE" "$RELEASE_BASE_DIR/"
    cd "$RELEASE_BASE_DIR" || exit 1
else
    print_error "压缩失败"
    rm -rf "$TEMP_DIR"
    exit 1
fi

# 清理临时目录
rm -rf "$TEMP_DIR"

# 检查远程服务器上是否已有服务在运行
print_info "检查远程服务状态..."
ssh "$REMOTE_SERVER" "if [ -d $REMOTE_DIR ]; then cd $REMOTE_DIR && if [ -f stop.sh ]; then chmod +x stop.sh && ./stop.sh 2>/dev/null || true; fi; fi" 2>/dev/null

# 创建远程目录
print_info "创建远程目录结构..."
ssh "$REMOTE_SERVER" "mkdir -p ~/moox/server ~/moox/data"

# 上传到远程服务器
print_info "开始上传到远程服务器: $REMOTE_SERVER"
if scp "$ZIP_FILE" "$REMOTE_SERVER:/tmp/"; then
    print_success "文件已成功上传到 $REMOTE_SERVER:/tmp/$ZIP_FILE"
else
    print_error "上传失败"
    rm -f "$ZIP_FILE"
    exit 1
fi

# 在远程服务器上解压并启动服务
print_info "在远程服务器上部署服务..."
ssh "$REMOTE_SERVER" << EOF
set -e

# 备份旧版本（如果存在）
if [ -d ~/moox/server ]; then
    echo "备份旧版本..."
    rm -rf ~/moox/server.bak
    mv ~/moox/server ~/moox/server.bak
fi

# 解压新版本
echo "解压新版本到 ~/moox..."
cd ~/moox
unzip -q -o /tmp/$ZIP_FILE
rm -f /tmp/$ZIP_FILE

# 恢复日志目录（如果有备份）
if [ -d ~/moox/server.bak/log ]; then
    echo "恢复日志目录..."
    cp -r ~/moox/server.bak/log ~/moox/server/ 2>/dev/null || true
fi

# 创建指向共享数据目录的软链接
echo "创建数据目录链接..."
cd ~/moox/server
if [ -d data ]; then
    rm -rf data
fi
ln -s ~/moox/data data

# 设置执行权限
chmod +x start.sh stop.sh bin/*

# 启动服务
echo "启动服务..."
./start.sh

# 等待服务启动
sleep 3

# 检查服务状态
if [ -f *.pid ] && ps -p \$(cat *.pid) > /dev/null 2>&1; then
    echo "服务启动成功"
    echo "查看日志: tail -f log/app.log"
else
    echo "服务可能未成功启动，请检查日志"
fi
EOF

if [ $? -eq 0 ]; then
    print_success "部署完成!"
    print_info "远程服务目录: ~/moox/server"
    print_info "共享数据目录: ~/moox/data"
    print_info "查看远程日志: ssh $REMOTE_SERVER 'tail -f ~/moox/server/log/app.log'"
else
    print_error "部署过程中出现错误"
fi

# 清理本地压缩文件
print_info "清理本地压缩文件..."
rm -f "$ZIP_FILE"