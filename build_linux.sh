#! /bin/sh
# 构建命令
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o ab-test

echo "编译成功"