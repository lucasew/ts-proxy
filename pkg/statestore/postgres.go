package statestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	statedb "github.com/lucasew/ts-proxy/pkg/statestore/db"
	"tailscale.com/ipn"
)

// postgresBackend shares one lewkit database connection across every server.
type postgresBackend struct {
	arg *statedb.DBArg
}

func openPostgresBackend(ctx context.Context, url string) (*postgresBackend, error) {
	arg := new(statedb.DBArg)
	if err := arg.Parse(url); err != nil {
		return nil, fmt.Errorf("parse postgres state store: %w", err)
	}
	if err := arg.Open(ctx); err != nil {
		return nil, fmt.Errorf("open postgres state store: %w", err)
	}
	return &postgresBackend{arg: arg}, nil
}

func (b *postgresBackend) Store(server string) (ipn.StateStore, error) {
	conn := b.arg.Value()
	if conn == nil {
		return nil, fmt.Errorf("postgres state store is not open")
	}
	q := conn.Queries()
	if q == nil {
		return nil, fmt.Errorf("postgres state store has no queries")
	}
	return &postgresStore{q: q, server: server}, nil
}

func (b *postgresBackend) Close() error {
	conn := b.arg.Value()
	if conn == nil {
		return nil
	}
	return conn.Close()
}

// postgresStore stores each ipn.StateKey under the server slug.
type postgresStore struct {
	q      statedb.Queries
	server string
}

func (s *postgresStore) ReadState(id ipn.StateKey) ([]byte, error) {
	value, err := s.q.GetState(context.Background(), statedb.GetStateParams{
		Server: s.server,
		Key:    string(id),
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ipn.ErrStateNotExist
	}
	if err != nil {
		return nil, err
	}
	return value, nil
}

func (s *postgresStore) WriteState(id ipn.StateKey, value []byte) error {
	if value == nil {
		return s.q.DeleteState(context.Background(), statedb.DeleteStateParams{
			Server: s.server,
			Key:    string(id),
		})
	}
	return s.q.UpsertState(context.Background(), statedb.UpsertStateParams{
		Server: s.server,
		Key:    string(id),
		Value:  value,
	})
}
