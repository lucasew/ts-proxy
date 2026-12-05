#!/bin/sh
# Regenerate this package with lewkit's sqlc generator.
#
# The generator lives in a throwaway module so the sqlc dependency tree stays
# out of the ts-proxy go.mod.
set -eu

dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
repo=$(CDPATH='' cd -- "$dir/../../.." && pwd)
version=$(cd "$repo" && go list -m -f '{{.Version}}' github.com/lewtec/lewkit)

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

cat >"$tmp/go.mod" <<EOF
module gendb

go 1.27.0

require github.com/lewtec/lewkit $version
EOF

cat >"$tmp/main.go" <<'EOF'
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/lewtec/lewkit/x/db/generate"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: gendb DIR")
		os.Exit(2)
	}
	if err := generate.Run(context.Background(), os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
EOF

cd "$tmp"
go mod tidy >/dev/null
go run . "$dir"
