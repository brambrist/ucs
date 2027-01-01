package server

import (
	"context"
	"errors"

	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/brambrist/ucs"
	"github.com/brambrist/ucs/internal/store"
)

// fakeBackend is a storageBackend that holds no MongoDB: every call is
// recorded or fails on demand.
type fakeBackend struct {
	checks        int
	checkErr      error
	setups        int
	setup         func(context.Context) error
	exported      store.ArchiveSnapshot
	restoreErr    error
	restored      *store.ArchiveSnapshot
	disconnects   int
	disconnectErr error
}

func (b *fakeBackend) WithinTransaction(context.Context, func(store.Transaction) error) error {
	return errors.New("the fake backend runs no transaction")
}

func (b *fakeBackend) CheckSchema(context.Context) error { b.checks++; return b.checkErr }

func (b *fakeBackend) ApplySchema(ctx context.Context) error {
	b.setups++
	if b.setup != nil {
		return b.setup(ctx)
	}

	return nil
}

func (b *fakeBackend) ExportNamespace(context.Context) (store.ArchiveSnapshot, error) {
	return b.exported, nil
}

func (b *fakeBackend) RestoreNamespace(_ context.Context, snapshot store.ArchiveSnapshot) error {
	restored := snapshot
	b.restored = &restored

	return b.restoreErr
}

func (b *fakeBackend) Database() *mongo.Database { return nil }

func (b *fakeBackend) Disconnect(context.Context) error {
	b.disconnects++
	return b.disconnectErr
}

// fakeReader is a serverReader that resolves from a function.
type fakeReader struct {
	resolve func(context.Context, ucs.Selector) (ucs.Snapshot, error)
	ready   bool
	closes  int
}

func (r *fakeReader) Resolve(ctx context.Context, selector ucs.Selector) (ucs.Snapshot, error) {
	return r.resolve(ctx, selector)
}

func (r *fakeReader) Ready() bool { return r.ready }

func (r *fakeReader) Close() { r.closes++ }
