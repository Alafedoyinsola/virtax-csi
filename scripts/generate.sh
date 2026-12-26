#!/usr/bin/env bash
# Makes internal/pb from virtax's protos. Needs protoc and Go.
set -euo pipefail
cd "$(dirname "$0")/.."
module=github.com/Alafedoyinsola/virtax-csi
export GOBIN=$PWD/.bin PATH=$PWD/.bin:$PATH
go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.12
go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.6.0
options=(--go_opt=module=$module --go-grpc_opt=module=$module)
files=()
while read -r file; do
  case $file in
    virtax/control/*) package=control/$(basename "$file" .proto);;
    *) package=$(basename "$(dirname "$file")");;
  esac
  options+=("--go_opt=M$file=$module/internal/pb/$package" "--go-grpc_opt=M$file=$module/internal/pb/$package")
  files+=("$file")
done < <(cd proto && find virtax -name '*.proto' | sort)
rm -rf internal/pb
protoc -I proto --go_out=. --go-grpc_out=. "${options[@]}" "${files[@]}"
