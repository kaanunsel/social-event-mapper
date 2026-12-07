package postgres

import (
	"context"
	"errors"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// execer abstracts pgxpool.Pool and pgx.Tx so repository methods can execute
// against either the default pool or an ambient transaction.
type execer interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type txContextKey struct{}

type contextualRunner struct {
	fallback execer
}

func (r contextualRunner) Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error) {
	return runnerFromContext(ctx, r.fallback).Exec(ctx, sql, arguments...)
}

func (r contextualRunner) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return runnerFromContext(ctx, r.fallback).Query(ctx, sql, args...)
}

func (r contextualRunner) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return runnerFromContext(ctx, r.fallback).QueryRow(ctx, sql, args...)
}

func withTx(ctx context.Context, tx pgx.Tx) context.Context {
	return context.WithValue(ctx, txContextKey{}, tx)
}

func txFromContext(ctx context.Context) pgx.Tx {
	tx, _ := ctx.Value(txContextKey{}).(pgx.Tx)
	return tx
}

func runnerFromContext(ctx context.Context, fallback execer) execer {
	if tx := txFromContext(ctx); tx != nil {
		return tx
	}

	return fallback
}

// newReadRunner constructs a contextualRunner that routes non-transactional
// reads across readPools in round-robin order with automatic failover to the
// primary pool. Any call running inside an ambient transaction always stays on
// that transaction (primary).
func newReadRunner(primary *pgxpool.Pool, readPools ...*pgxpool.Pool) execer {
	replicas := make([]execer, 0, len(readPools))
	for _, rp := range readPools {
		if rp != nil && rp != primary {
			replicas = append(replicas, rp)
		}
	}
	if len(replicas) == 0 {
		return contextualRunner{fallback: primary}
	}
	return contextualRunner{
		fallback: newReadRouter(primary, replicas...),
	}
}

// readRouter distributes read queries across standby replicas in round-robin
// order and transparently falls back to healthy replicas or the primary on
// transport/shutdown errors. Write Exec calls always target the primary.
type readRouter struct {
	primary  execer
	replicas []execer
	mu       sync.Mutex
	next     int
}

func newReadRouter(primary execer, replicas ...execer) *readRouter {
	filtered := make([]execer, 0, len(replicas))
	for _, replica := range replicas {
		if replica != nil {
			filtered = append(filtered, replica)
		}
	}
	return &readRouter{
		primary:  primary,
		replicas: filtered,
	}
}

func (r *readRouter) Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error) {
	return r.primary.Exec(ctx, sql, arguments...)
}

func (r *readRouter) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	candidates := r.orderedCandidates()
	var lastErr error
	for i, candidate := range candidates {
		rows, err := candidate.Query(ctx, sql, args...)
		if err == nil {
			return rows, nil
		}
		lastErr = err
		if i == len(candidates)-1 || !shouldFailoverRead(ctx, err) {
			return nil, err
		}
	}
	return nil, lastErr
}

func (r *readRouter) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return &failoverRow{
		ctx:        ctx,
		sql:        sql,
		args:       args,
		candidates: r.orderedCandidates(),
	}
}

func (r *readRouter) orderedCandidates() []execer {
	if len(r.replicas) == 0 {
		return []execer{r.primary}
	}

	n := len(r.replicas)
	r.mu.Lock()
	start := r.next % n
	r.next = (start + 1) % n
	r.mu.Unlock()
	candidates := make([]execer, 0, n+1)
	for i := 0; i < n; i++ {
		candidates = append(candidates, r.replicas[(start+i)%n])
	}
	if r.primary != nil {
		candidates = append(candidates, r.primary)
	}
	return candidates
}

type failoverRow struct {
	ctx        context.Context
	sql        string
	args       []any
	candidates []execer
}

func (f *failoverRow) Scan(dest ...any) error {
	var lastErr error
	for i, candidate := range f.candidates {
		err := candidate.QueryRow(f.ctx, f.sql, f.args...).Scan(dest...)
		if err == nil {
			return nil
		}
		lastErr = err
		if i == len(f.candidates)-1 || !shouldFailoverRead(f.ctx, err) {
			return err
		}
	}
	return lastErr
}

// shouldFailoverRead returns true only for transport/connection failures or
// PostgreSQL server shutdown/startup codes where retrying another node is safe.
// Application-level SQL errors, pgx.ErrNoRows, and canceled contexts are never
// retried.
func shouldFailoverRead(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}

	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "57P01", // admin_shutdown
			"57P02", // crash_shutdown
			"57P03": // cannot_connect_now
			return true
		default:
			return false
		}
	}

	return true
}
