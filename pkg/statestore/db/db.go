// Package db is the postgres store for tsnet node state.
//
// Queries and migrations live under postgres/. go generate runs lewkit's
// sqlc generator (output, FS, Queries, New, DBArg). The generator comes from
// the lewkit tool dependency in go.mod, so it always matches the lewkit
// version the package is built against.
package db

//go:generate go tool lewkit generate db .
