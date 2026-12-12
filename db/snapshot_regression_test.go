package db

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dcnetio/gothreads-lib/core/app"
	"github.com/dcnetio/gothreads-lib/net"
	pb "github.com/dcnetio/gothreads-lib/net/pb"

	core "github.com/dcnetio/gothreads-lib/core/db"
	"github.com/dcnetio/gothreads-lib/core/thread"
	"github.com/dcnetio/gothreads-lib/util"
	ds "github.com/ipfs/go-datastore"
	"github.com/multiformats/go-multibase"
)

func snapshotTestRow(t *testing.T, key, value string) string {
	t.Helper()
	encoded, err := multibase.Encode(multibase.Base64, []byte(value))
	if err != nil {
		t.Fatal(err)
	}
	return key + "|" + encoded
}

type snapshotReadFailure struct{}

func (snapshotReadFailure) Read([]byte) (int, error) { return 0, errors.New("injected reader failure") }

func TestSyncSnapshotImportAtomicAndFinalLine(t *testing.T) {
	manager, clean := createTestManager(t)
	defer clean()
	ctx := context.Background()
	database := createDBAndAddData(t, ctx, manager)
	id := database.connector.ThreadID()
	row := snapshotTestRow(t, "/db/collection/Person/imported", `{"_id":"imported","name":"restored","age":20}`)
	if err := manager.importDBStateFromReader(id, bufio.NewReader(strings.NewReader(row+"\nbroken")), nil); err == nil {
		t.Fatal("malformed snapshot accepted")
	}
	exists, _ := database.datastore.Has(ctx, ds.NewKey("/db/collection/Person/imported"))
	if exists {
		t.Fatal("failed import committed a partial document")
	}
	brokenReader := io.MultiReader(strings.NewReader(row+"\n"), snapshotReadFailure{})
	if err := manager.importDBStateFromReader(id, bufio.NewReader(brokenReader), nil); err == nil {
		t.Fatal("reader failure swallowed")
	}
	exists, _ = database.datastore.Has(ctx, ds.NewKey("/db/collection/Person/imported"))
	if exists {
		t.Fatal("reader failure committed a partial document")
	}
	if err := manager.importDBStateFromReader(id, bufio.NewReader(strings.NewReader(row)), nil); err != nil {
		t.Fatal(err)
	}
	exists, _ = database.datastore.Has(ctx, ds.NewKey("/db/collection/Person/imported"))
	if !exists {
		t.Fatal("last line without newline was dropped")
	}
	collection := database.GetCollection("Person")
	if err := collection.Delete(core.InstanceID("imported")); err != nil {
		t.Fatal(err)
	}
	if err := manager.importDBStateFromReader(id, bufio.NewReader(strings.NewReader(row)), nil); err != nil {
		t.Fatal(err)
	}
	exists, _ = database.datastore.Has(ctx, ds.NewKey("/db/collection/Person/imported"))
	if exists {
		t.Fatal("snapshot resurrected a locally deleted document")
	}
}

func TestSyncSnapshotHeaderCompatibility(t *testing.T) {
	manager, clean := createTestManager(t)
	defer clean()
	database := createDBAndAddData(t, context.Background(), manager)
	path := filepath.Join(t.TempDir(), "snapshot")
	if _, err := manager.ExportDBToFile(context.Background(), database.connector.ThreadID(), path, nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	header := bytes.SplitN(data, []byte("\n"), 2)[0]
	for _, value := range [][]byte{header, append(bytes.Repeat([]byte("x"), 32), header...)} {
		logs, err := parseSnapshotLogs(value)
		if err != nil || len(logs) == 0 {
			t.Fatalf("valid header rejected: %v", err)
		}
	}
	for _, value := range [][]byte{nil, []byte("bad"), []byte("short"), append(header, []byte(";broken")...)} {
		if _, err := parseSnapshotLogs(value); err == nil {
			t.Fatalf("invalid header accepted: %q", value)
		}
	}
}

type failInstallHeads struct{ app.Net }

func (failInstallHeads) PreLoadLogs(thread.ID, []pb.Log) error {
	return errors.New("interrupted after rows")
}

func TestSyncSnapshotFailureRetryAndReuse(t *testing.T) {
	source, sourceClean := createTestManager(t)
	defer sourceClean()
	target, targetClean := createTestManager(t)
	defer targetClean()
	ctx := context.Background()
	database := createDBAndAddData(t, ctx, source)
	id := database.connector.ThreadID()
	path := filepath.Join(t.TempDir(), "snapshot")
	info, err := source.network.GetThread(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.ExportDBToFile(ctx, id, path, info.Key.Read()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	opts := []NewManagedOption{WithNewManagedCollections(CollectionConfig{Name: "Person", Schema: util.SchemaFromSchemaString(jsonSchema)}), WithNewManagedBackfillBlock(true)}
	if err := target.PreloadDBFromReader(ctx, strings.NewReader(string(data)+"\nbroken"), info.Addrs[0], info.Key, opts...); err == nil {
		t.Fatal("corrupt snapshot accepted")
	}
	target.lk.RLock()
	restored := target.dbs[id]
	target.lk.RUnlock()
	if restored == nil {
		t.Fatal("failed import not retryable")
	}
	if _, err := target.GetDB(ctx, id); !errors.Is(err, ErrSnapshotPending) {
		t.Fatalf("pending DB visible: %v", err)
	}
	if _, err := restored.GetCollection("Person").Create([]byte(`{"_id":"","age":20,"name":"pending"}`)); !errors.Is(err, ErrSnapshotPending) {
		t.Fatalf("pending DB writable: %v", err)
	}
	if err := target.network.PullThread(ctx, id); !errors.Is(err, ErrSnapshotPending) {
		t.Fatalf("pending DB synced: %v", err)
	}
	rows, err := restored.GetCollection("Person").Find(&Query{})
	if err != nil || len(rows) != 0 {
		t.Fatalf("partial snapshot committed: %d %v", len(rows), err)
	}
	before, err := target.network.GetThread(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, lg := range before.Logs {
		if lg.ID == info.Logs[0].ID && lg.Head.ID.Defined() {
			t.Fatal("snapshot head advanced before rows committed")
		}
	}
	if _, err := target.NewDBFromAddr(ctx, info.Addrs[0], info.Key, opts...); !errors.Is(err, ErrSnapshotPending) {
		t.Fatalf("incomplete snapshot reported ready: %v", err)
	}
	if _, err := target.ExportDBToFile(ctx, id, filepath.Join(t.TempDir(), "incomplete"), nil); !errors.Is(err, ErrSnapshotPending) {
		t.Fatalf("incomplete snapshot exported: %v", err)
	}
	original := target.network
	target.network = failInstallHeads{original}
	err = target.PreloadDBFromReader(ctx, bytes.NewReader(data), info.Addrs[0], info.Key, opts...)
	target.network = original
	if err == nil || err.Error() != "interrupted after rows" {
		t.Fatalf("injection failed: %v", err)
	}
	other := append(bytes.Repeat([]byte("x"), 32), data...)
	if err := target.PreloadDBFromReader(ctx, bytes.NewReader(other), info.Addrs[0], info.Key, opts...); err == nil {
		t.Fatal("mixed snapshots after interrupted installation")
	}
	if err := target.PreloadDBFromReader(ctx, bytes.NewReader(data), info.Addrs[0], info.Key, opts...); err != nil {
		t.Fatal(err)
	}
	rows, err = restored.GetCollection("Person").Find(&Query{})
	if err != nil || len(rows) != 1 {
		t.Fatalf("snapshot retry failed: %d %v", len(rows), err)
	}
	reused, err := target.NewDBFromAddr(ctx, info.Addrs[0], info.Key, opts...)
	if err != nil || reused != restored {
		t.Fatalf("existing DB not reused: %v", err)
	}
	rows, err = reused.GetCollection("Person").Find(&Query{})
	if err != nil || len(rows) != 1 {
		t.Fatal("refresh lost existing documents")
	}
	if err := target.PreloadDBFromSource(ctx, func() (io.ReadCloser, error) { t.Fatal("opened redundant snapshot"); return nil, nil }, info.Addrs[0], info.Key, opts...); err != nil {
		t.Fatal(err)
	}
	wrongKey := thread.NewRandomKey()
	if _, err := target.NewDBFromAddr(ctx, info.Addrs[0], wrongKey, opts...); err == nil {
		t.Fatal("existing DB accepted mismatched key")
	}
}

func TestSyncSnapshotWaitsForRecordCommit(t *testing.T) {
	manager, clean := createTestManager(t)
	defer clean()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	database := createDBAndAddData(t, ctx, manager)
	id := database.connector.ThreadID()
	info, err := manager.network.GetThread(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var lg thread.LogInfo
	for _, candidate := range info.Logs {
		if candidate.Head.ID.Defined() {
			lg = candidate
			break
		}
	}
	record, err := manager.network.GetRecord(ctx, id, lg.Head.ID)
	if err != nil {
		t.Fatal(err)
	}
	applied := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	done := make(chan error, 1)
	go func() {
		done <- database.HandleNetRecordWithCommit(ctx, net.NewRecord(record, id, lg.ID), info.Key, func(apply func() error) error {
			if err := apply(); err != nil {
				return err
			}
			close(applied)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	select {
	case <-applied:
	case err := <-done:
		t.Fatalf("record application failed: %v", err)
	case <-ctx.Done():
		t.Fatal("record application stalled")
	}
	exported := make(chan error, 1)
	path := filepath.Join(t.TempDir(), "snapshot")
	started := make(chan struct{})
	go func() {
		close(started)
		_, err := manager.ExportDBToFile(ctx, id, path, nil)
		exported <- err
	}()
	<-started
	select {
	case err := <-exported:
		t.Fatalf("snapshot escaped uncommitted head: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	release <- struct{}{}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-exported:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("snapshot deadlocked after record commit")
	}
}
