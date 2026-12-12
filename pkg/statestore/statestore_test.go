package statestore

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	statedb "github.com/lucasew/ts-proxy/pkg/statestore/db"
	"tailscale.com/ipn"
)

func openState(t *testing.T, raw string) *State {
	t.Helper()
	var state State
	require.NoError(t, state.Parse(raw))
	require.NoError(t, state.Open(t.Context()))
	t.Cleanup(func() { require.NoError(t, state.Close()) })
	return &state
}

func TestStateParse(t *testing.T) {
	tests := []struct {
		name     string
		raw      string
		wantKind Kind
		wantLoc  string
		wantErr  bool
	}{
		{name: "empty is unset", raw: ""},
		{name: "bare path", raw: "/tmp/state", wantKind: KindFile, wantLoc: "/tmp/state"},
		{name: "file URL", raw: "file:/tmp/state", wantKind: KindFile, wantLoc: "/tmp/state"},
		{name: "file URL with hostless slash", raw: "file:///tmp/state", wantKind: KindFile, wantLoc: "/tmp/state"},
		{name: "postgres URL", raw: "postgres://user:pass@localhost/db", wantKind: KindPostgres, wantLoc: "postgres://user:pass@localhost/db"},
		{name: "postgresql URL", raw: "postgresql://localhost/db", wantKind: KindPostgres, wantLoc: "postgresql://localhost/db"},
		{name: "unknown scheme", raw: "mysql://localhost/db", wantErr: true},
		{name: "empty file path", raw: "file:", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kind, loc, err := parseState(tt.raw)
			if tt.wantErr {
				require.Error(t, err)
				assert.ErrorIs(t, err, ErrInvalidState)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantKind, kind)
			assert.Equal(t, tt.wantLoc, loc)
		})
	}
}

func TestStateParseAndSet(t *testing.T) {
	var state State
	require.False(t, state.ArgSet())
	require.False(t, state.IsSet())
	require.NoError(t, state.Parse("postgres://localhost/db"))
	assert.False(t, state.ArgSet(), "Parse must not mark the flag as set")
	assert.True(t, state.IsSet())
	state.MarkSet()
	assert.True(t, state.ArgSet())
	assert.Equal(t, "postgres://localhost/db", state.Raw())
	assert.Equal(t, "postgres://localhost/db", state.String())
}

func TestStateKind(t *testing.T) {
	var unset State
	assert.Equal(t, Kind(""), unset.Kind())

	var file State
	require.NoError(t, file.Parse("/tmp/state"))
	assert.Equal(t, KindFile, file.Kind())

	var pg State
	require.NoError(t, pg.Parse("postgres://localhost/db"))
	assert.Equal(t, KindPostgres, pg.Kind())
}

func TestStateParseRejectsUnknownScheme(t *testing.T) {
	var state State
	require.ErrorIs(t, state.Parse("redis://localhost/0"), ErrInvalidState)
}

func TestStateParseRejectsEmptyFilePath(t *testing.T) {
	var state State
	require.ErrorIs(t, state.Parse("file:"), ErrInvalidState)
}

func TestStateValidate(t *testing.T) {
	var unset State
	require.ErrorIs(t, unset.Validate(), ErrStateRequired)

	var valid State
	require.NoError(t, valid.Parse("/tmp/state"))
	require.NoError(t, valid.Validate())
}

func TestStateOpenRequiresValue(t *testing.T) {
	var state State
	require.NoError(t, state.Parse(""))
	require.ErrorIs(t, state.Open(t.Context()), ErrStateRequired)
}

func TestStateOpenTwiceFails(t *testing.T) {
	root := t.TempDir()
	state := openState(t, "file:"+root)
	require.Error(t, state.Open(t.Context()))
}

func TestStateStoreBeforeOpen(t *testing.T) {
	var state State
	require.NoError(t, state.Parse("/tmp/state"))
	_, err := state.Store("web")
	require.ErrorIs(t, err, ErrStateNotOpen)
	require.Nil(t, state.Value())
}

func TestStateTextRoundTrip(t *testing.T) {
	var bare State
	require.NoError(t, bare.UnmarshalText([]byte("/tmp/state")))
	text, err := bare.MarshalText()
	require.NoError(t, err)
	assert.Equal(t, "file:/tmp/state", string(text))

	var pg State
	require.NoError(t, pg.UnmarshalText([]byte("postgres://localhost/db")))
	text, err = pg.MarshalText()
	require.NoError(t, err)
	assert.Equal(t, "postgres://localhost/db", string(text))

	var unset State
	text, err = unset.MarshalText()
	require.NoError(t, err)
	assert.Empty(t, text)
}

func TestStateDirFile(t *testing.T) {
	state := openState(t, "file:/var/lib/ts-proxy")
	assert.Equal(t, "/var/lib/ts-proxy/web", state.Dir("web"))
}

func TestStateDirPostgres(t *testing.T) {
	var state State
	require.NoError(t, state.Parse("postgres://localhost/db"))
	dir := state.Dir("web")
	assert.Equal(t, "web", filepath.Base(dir))
	assert.Contains(t, dir, "ts-proxy")
}

func TestFileBackendRoundTrip(t *testing.T) {
	root := t.TempDir()
	state := openState(t, "file:"+root)
	store, err := state.Store("web")
	require.NoError(t, err)

	_, err = store.ReadState(ipn.StateKey("missing"))
	require.ErrorIs(t, err, ipn.ErrStateNotExist)

	require.NoError(t, store.WriteState(ipn.StateKey("profile"), []byte("hello")))
	value, err := store.ReadState(ipn.StateKey("profile"))
	require.NoError(t, err)
	assert.Equal(t, "hello", string(value))

	path := filepath.Join(root, "web", "tailscaled.state")
	_, err = os.Stat(path)
	require.NoError(t, err)

	// A second state over the same directory reads the persisted value.
	again := openState(t, "file:"+root)
	store, err = again.Store("web")
	require.NoError(t, err)
	value, err = store.ReadState(ipn.StateKey("profile"))
	require.NoError(t, err)
	assert.Equal(t, "hello", string(value))

	require.NoError(t, store.WriteState(ipn.StateKey("profile"), nil))
	_, err = store.ReadState(ipn.StateKey("profile"))
	require.ErrorIs(t, err, ipn.ErrStateNotExist)
}

func TestStateNamespacesByKey(t *testing.T) {
	root := t.TempDir()
	state := openState(t, "file:"+root)

	web, err := state.Store("web")
	require.NoError(t, err)
	api, err := state.Store("api")
	require.NoError(t, err)

	require.NoError(t, web.WriteState(ipn.StateKey("profile"), []byte("web-value")))
	value, err := web.ReadState(ipn.StateKey("profile"))
	require.NoError(t, err)
	assert.Equal(t, "web-value", string(value))

	_, err = api.ReadState(ipn.StateKey("profile"))
	require.ErrorIs(t, err, ipn.ErrStateNotExist)
}

func TestPostgresStoreNamespacesByServer(t *testing.T) {
	q := &fakeQueries{values: map[string][]byte{
		"web/profile": []byte("web-value"),
		"api/profile": []byte("api-value"),
	}}

	web := &postgresStore{q: q, server: "web"}
	value, err := web.ReadState(ipn.StateKey("profile"))
	require.NoError(t, err)
	assert.Equal(t, "web-value", string(value))

	api := &postgresStore{q: q, server: "api"}
	value, err = api.ReadState(ipn.StateKey("profile"))
	require.NoError(t, err)
	assert.Equal(t, "api-value", string(value))
}

func TestPostgresStoreMissingIsNotExist(t *testing.T) {
	store := &postgresStore{q: &fakeQueries{values: map[string][]byte{}}, server: "web"}
	_, err := store.ReadState(ipn.StateKey("missing"))
	require.ErrorIs(t, err, ipn.ErrStateNotExist)
}

func TestPostgresStoreReadErrorPassesThrough(t *testing.T) {
	boom := errors.New("boom")
	store := &postgresStore{q: &fakeQueries{getErr: boom}, server: "web"}
	_, err := store.ReadState(ipn.StateKey("profile"))
	require.ErrorIs(t, err, boom)
}

func TestPostgresStoreWriteAndDelete(t *testing.T) {
	q := &fakeQueries{values: map[string][]byte{}}
	store := &postgresStore{q: q, server: "web"}

	require.NoError(t, store.WriteState(ipn.StateKey("profile"), []byte("v")))
	value, err := store.ReadState(ipn.StateKey("profile"))
	require.NoError(t, err)
	assert.Equal(t, "v", string(value))

	require.NoError(t, store.WriteState(ipn.StateKey("profile"), nil))
	_, err = store.ReadState(ipn.StateKey("profile"))
	require.ErrorIs(t, err, ipn.ErrStateNotExist)
}

// fakeQueries implements statedb.Queries in memory.
type fakeQueries struct {
	values map[string][]byte
	getErr error
}

func (f *fakeQueries) GetState(_ context.Context, arg statedb.GetStateParams) ([]byte, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	v, ok := f.values[arg.Server+"/"+arg.Key]
	if !ok {
		return nil, sql.ErrNoRows
	}
	return v, nil
}

func (f *fakeQueries) UpsertState(_ context.Context, arg statedb.UpsertStateParams) error {
	f.values[arg.Server+"/"+arg.Key] = arg.Value
	return nil
}

func (f *fakeQueries) DeleteState(_ context.Context, arg statedb.DeleteStateParams) error {
	delete(f.values, arg.Server+"/"+arg.Key)
	return nil
}

var _ statedb.Queries = (*fakeQueries)(nil)
