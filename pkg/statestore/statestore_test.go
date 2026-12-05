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

	"github.com/lucasew/ts-proxy/pkg/config"
	statedb "github.com/lucasew/ts-proxy/pkg/statestore/db"
	"tailscale.com/ipn"
)

func openArg(t *testing.T, raw, stateDir string) *Arg {
	t.Helper()
	var arg Arg
	require.NoError(t, arg.Parse(raw))
	require.NoError(t, arg.Open(t.Context(), stateDir))
	t.Cleanup(func() { require.NoError(t, arg.Close()) })
	return &arg
}

func TestArgParseAndSet(t *testing.T) {
	var arg Arg
	require.False(t, arg.ArgSet())
	require.NoError(t, arg.Parse("postgres://localhost/db"))
	assert.False(t, arg.ArgSet(), "Parse must not mark the flag as set")
	arg.MarkSet()
	assert.True(t, arg.ArgSet())
	assert.Equal(t, "postgres://localhost/db", arg.Raw())
}

func TestArgParseRejectsUnknownScheme(t *testing.T) {
	var arg Arg
	require.ErrorIs(t, arg.Parse("redis://localhost/0"), config.ErrStateStore)
}

func TestArgParseRejectsEmptyFilePath(t *testing.T) {
	var arg Arg
	require.ErrorIs(t, arg.Parse("file:"), config.ErrStateStore)
}

func TestArgOpenRejectsEmptyPath(t *testing.T) {
	var arg Arg
	require.NoError(t, arg.Parse(""))
	require.Error(t, arg.Open(t.Context(), ""))
}

func TestArgOpenTwiceFails(t *testing.T) {
	root := t.TempDir()
	arg := openArg(t, "file:"+root, root)
	require.Error(t, arg.Open(t.Context(), root))
}

func TestFileBackendRoundTrip(t *testing.T) {
	root := t.TempDir()
	arg := openArg(t, "file:"+root, root)
	store, err := arg.Value()("web")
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

	// A second arg over the same directory reads the persisted value.
	again := openArg(t, "file:"+root, root)
	store, err = again.Value()("web")
	require.NoError(t, err)
	value, err = store.ReadState(ipn.StateKey("profile"))
	require.NoError(t, err)
	assert.Equal(t, "hello", string(value))

	require.NoError(t, store.WriteState(ipn.StateKey("profile"), nil))
	_, err = store.ReadState(ipn.StateKey("profile"))
	require.ErrorIs(t, err, ipn.ErrStateNotExist)
}

func TestArgValueNamespacesByKey(t *testing.T) {
	root := t.TempDir()
	arg := openArg(t, "", root)
	store := arg.Value()
	require.NotNil(t, store)

	web, err := store("web")
	require.NoError(t, err)
	api, err := store("api")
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
