#!/usr/bin/env bash
set -euo pipefail

REPO_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
(cd "$REPO_DIR" && go run ./dev/check-idl.go)

CURDIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../entity" && pwd);
cd "${CURDIR}";

SRC_DIR=${CURDIR};
GO_DST_DIR=${CURDIR};

# Retired protobuf sources must not leave callable generated services behind.
for artifact in "$CURDIR"/*.pb.go; do
    [[ "$artifact" == *_grpc.pb.go ]] && continue
    base=$(basename "$artifact" .pb.go)
    [[ -f "$CURDIR/$base.proto" ]] && continue
    for output in "$artifact" "$CURDIR/${base}_grpc.pb.go" "$CURDIR/../frontend/src/entity/${base}.ts" "$CURDIR/../frontend/src/entity/${base}.client.ts"; do
        if [[ -f "$output" ]] && grep -qE '@generated|Code generated' "$output"; then
            rm -f -- "$output"
        fi
    done
    rm -f -- "$CURDIR/${base}.oneof_gen.go"
done

protoc --go_out="$GO_DST_DIR" --go_opt=paths=source_relative \
    --go-grpc_out="$GO_DST_DIR" --go-grpc_opt=paths=source_relative \
    -I="$SRC_DIR" "$SRC_DIR"/*.proto

# Remove only generated RPC artifacts whose source no longer declares a service.
for source in ./*.proto; do
    if grep -qE '^[[:space:]]*service[[:space:]]' "$source"; then
        continue
    fi
    base=$(basename "$source" .proto)
    for artifact in "$CURDIR/${base}_grpc.pb.go" "$CURDIR/../frontend/src/entity/${base}.client.ts"; do
        if [[ -f "$artifact" ]] && grep -qE '@generated|Code generated' "$artifact"; then
            rm -f -- "$artifact"
        fi
    done
done

go generate ./...

# The frozen legacy wire adapter is generated independently of the current API.
LEGACY_DIR="$CURDIR/../internal/migrate/legacy/pb"
protoc --go_out="$LEGACY_DIR" --go_opt=paths=source_relative -I="$LEGACY_DIR" "$LEGACY_DIR/legacy.proto"
if [[ -f "$LEGACY_DIR/v1.pb.go" ]] && grep -q 'Code generated' "$LEGACY_DIR/v1.pb.go"; then
    rm -f -- "$LEGACY_DIR/v1.pb.go"
fi

# The generator compiles the packages that own the values, which use the Go code generated above.
(cd "$REPO_DIR" && go run ./dev/generate-frontend-constants.go)

cd ../frontend;
pnpm run gen-proto;
