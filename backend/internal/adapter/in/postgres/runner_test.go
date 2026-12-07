package postgres

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type routerTestRow struct {
	err error
}

func (r routerTestRow) Scan(_ ...any) error {
	return r.err
}

type routerTestExecer struct {
	name        string
	execCalls   int
	queryCalls  int
	rowCalls    int
	queryErr    error
	rowErr      error
	execErr     error
	onQueryCall func(name string)
	onRowCall   func(name string)
}

func (f *routerTestExecer) Exec(_ context.Context, _ string, _ ...any) (pgconn.CommandTag, error) {
	f.execCalls++
	return pgconn.CommandTag{}, f.execErr
}

func (f *routerTestExecer) Query(_ context.Context, _ string, _ ...any) (pgx.Rows, error) {
	f.queryCalls++
	if f.onQueryCall != nil {
		f.onQueryCall(f.name)
	}
	return nil, f.queryErr
}

func (f *routerTestExecer) QueryRow(_ context.Context, _ string, _ ...any) pgx.Row {
	f.rowCalls++
	if f.onRowCall != nil {
		f.onRowCall(f.name)
	}
	return routerTestRow{err: f.rowErr}
}

func TestReadRouter_RoundRobinsAcrossReplicas(t *testing.T) {
	// given
	primary := &routerTestExecer{name: "primary"}
	replica1 := &routerTestExecer{name: "replica-1"}
	replica2 := &routerTestExecer{name: "replica-2"}
	var order []string
	record := func(name string) { order = append(order, name) }
	replica1.onQueryCall = record
	replica2.onQueryCall = record
	primary.onQueryCall = record
	router := newReadRouter(primary, replica1, replica2)

	// when
	for i := 0; i < 4; i++ {
		if _, err := router.Query(context.Background(), "SELECT 1"); err != nil {
			t.Fatalf("Query() error = %v", err)
		}
	}

	// then
	want := []string{"replica-1", "replica-2", "replica-1", "replica-2"}
	if len(order) != len(want) {
		t.Fatalf("expected %d calls, got %d (%v)", len(want), len(order), order)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("call %d routed to %s, want %s (full: %v)", i, order[i], want[i], order)
		}
	}
	if primary.queryCalls != 0 {
		t.Fatalf("expected primary not to be queried, got %d calls", primary.queryCalls)
	}
}

func TestReadRouter_ExecAlwaysTargetsPrimary(t *testing.T) {
	// given
	primary := &routerTestExecer{name: "primary"}
	replica1 := &routerTestExecer{name: "replica-1"}
	router := newReadRouter(primary, replica1)

	// when
	if _, err := router.Exec(context.Background(), "UPDATE event SET title = $1", "x"); err != nil {
		t.Fatalf("Exec() error = %v", err)
	}

	// then
	if primary.execCalls != 1 || replica1.execCalls != 0 {
		t.Fatalf("expected primary=1 replica=0, got primary=%d replica=%d", primary.execCalls, replica1.execCalls)
	}
}

func TestReadRouter_QueryFailsOverToHealthyReplicaAndPrimary(t *testing.T) {
	// given
	connErr := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	primary := &routerTestExecer{name: "primary"}
	replica1 := &routerTestExecer{name: "replica-1", queryErr: connErr}
	replica2 := &routerTestExecer{name: "replica-2", queryErr: &pgconn.PgError{Code: "57P01", Message: "terminating"}}
	router := newReadRouter(primary, replica1, replica2)

	// when
	_, err := router.Query(context.Background(), "SELECT 1")

	// then
	if err != nil {
		t.Fatalf("expected fallback to primary to succeed, got %v", err)
	}
	if replica1.queryCalls != 1 || replica2.queryCalls != 1 || primary.queryCalls != 1 {
		t.Fatalf("expected failover chain 1->1->1, got r1=%d r2=%d p=%d",
			replica1.queryCalls, replica2.queryCalls, primary.queryCalls)
	}
}

func TestReadRouter_QueryRowFailsOverOnConnectionError(t *testing.T) {
	// given
	primary := &routerTestExecer{name: "primary"}
	replica1 := &routerTestExecer{name: "replica-1", rowErr: errors.New("unexpected EOF")}
	replica2 := &routerTestExecer{name: "replica-2"}
	router := newReadRouter(primary, replica1, replica2)

	// when
	err := router.QueryRow(context.Background(), "SELECT 1").Scan()

	// then
	if err != nil {
		t.Fatalf("expected failover to replica-2 to succeed, got %v", err)
	}
	if replica1.rowCalls != 1 || replica2.rowCalls != 1 || primary.rowCalls != 0 {
		t.Fatalf("expected r1=1 r2=1 p=0, got r1=%d r2=%d p=%d",
			replica1.rowCalls, replica2.rowCalls, primary.rowCalls)
	}
}

func TestReadRouter_DoesNotRetrySQLErrorsOrNoRows(t *testing.T) {
	// given
	primary := &routerTestExecer{name: "primary"}
	replica1 := &routerTestExecer{name: "replica-1", rowErr: pgx.ErrNoRows}
	replica2 := &routerTestExecer{name: "replica-2", queryErr: &pgconn.PgError{Code: "42P01", Message: "undefined table"}}
	router := newReadRouter(primary, replica1, replica2)

	// when
	rowErr := router.QueryRow(context.Background(), "SELECT 1").Scan()
	_, queryErr := router.Query(context.Background(), "SELECT * FROM missing")

	// then
	if !errors.Is(rowErr, pgx.ErrNoRows) {
		t.Fatalf("expected ErrNoRows, got %v", rowErr)
	}
	if queryErr == nil {
		t.Fatal("expected SQL error, got nil")
	}
	if primary.rowCalls != 0 || primary.queryCalls != 0 {
		t.Fatalf("expected primary not to be called on SQL errors, got row=%d query=%d",
			primary.rowCalls, primary.queryCalls)
	}
}

func TestReadRouter_DoesNotRetryCanceledContext(t *testing.T) {
	// given
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	primary := &routerTestExecer{name: "primary"}
	replica1 := &routerTestExecer{name: "replica-1", queryErr: context.Canceled}
	router := newReadRouter(primary, replica1)

	// when
	_, err := router.Query(ctx, "SELECT 1")

	// then
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if primary.queryCalls != 0 {
		t.Fatalf("expected primary not to be called when context is canceled, got %d", primary.queryCalls)
	}
}

func TestContextualRunner_UsesAmbientTransactionOverReadRouter(t *testing.T) {
	// given
	primary := &routerTestExecer{name: "primary"}
	replica1 := &routerTestExecer{name: "replica-1"}
	runner := contextualRunner{fallback: newReadRouter(primary, replica1)}

	var tx queryRecordingTx
	txCtx := withTx(context.Background(), &tx)

	// when
	_, err := runner.Query(txCtx, "SELECT 1")

	// then
	if err != nil {
		t.Fatalf("Query() in tx error = %v", err)
	}
	if tx.queryCalls != 1 {
		t.Fatalf("expected tx.queryCalls = 1, got %d", tx.queryCalls)
	}
	if replica1.queryCalls != 0 || primary.queryCalls != 0 {
		t.Fatalf("expected ambient tx to bypass read router, got r1=%d p=%d",
			replica1.queryCalls, primary.queryCalls)
	}
}

type queryRecordingTx struct {
	pgx.Tx
	queryCalls int
}

func (f *queryRecordingTx) Query(_ context.Context, _ string, _ ...any) (pgx.Rows, error) {
	f.queryCalls++
	return nil, nil
}
