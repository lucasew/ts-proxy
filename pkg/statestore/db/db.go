// Package db is the postgres store for tsnet node state.
//
// Queries and migrations live under postgres/. go generate runs
// lewkit generate db (sqlc output, FS, Queries, New, DBArg).
package db

//go:generate ./generate.sh
