package database

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/url"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kaanunsel/social-event-mapper/backend/internal/infrastructure/config"
)

const replicaPingTimeout = 5 * time.Second

// PoolSet owns the primary write connection pool alongside zero or more
// read-replica pools configured via DB_READ_HOSTS.
type PoolSet struct {
	Primary  *pgxpool.Pool
	Replicas []*pgxpool.Pool
}

// Close releases the primary pool and every configured read-replica pool.
func (p *PoolSet) Close() {
	if p == nil {
		return
	}
	for _, replica := range p.Replicas {
		if replica != nil {
			replica.Close()
		}
	}
	if p.Primary != nil {
		p.Primary.Close()
	}
}

// OpenDB creates a pgx connection pool to the primary host from the given
// config and verifies connectivity with a ping. The caller is responsible for
// closing the pool.
func OpenDB(ctx context.Context, cfg *config.Config) (*pgxpool.Pool, error) {
	return openPool(ctx, cfg.DBHost, cfg, cfg.DBMaxConns)
}

// OpenPoolSet opens the required primary write pool and best-effort read
// replica pools from cfg.DBReadHosts. If a read replica is unreachable at
// startup, a warning is logged and that host is skipped so the API continues
// serving traffic using the remaining replicas or primary.
func OpenPoolSet(ctx context.Context, cfg *config.Config) (*PoolSet, error) {
	primary, err := openPool(ctx, cfg.DBHost, cfg, cfg.DBMaxConns)
	if err != nil {
		return nil, err
	}

	readMaxConns := cfg.DBReadMaxConns
	if readMaxConns == 0 {
		readMaxConns = cfg.DBMaxConns
	}

	replicas := make([]*pgxpool.Pool, 0, len(cfg.DBReadHosts))
	for _, host := range cfg.DBReadHosts {
		if host == "" || host == cfg.DBHost {
			continue
		}

		pingCtx, cancel := context.WithTimeout(ctx, replicaPingTimeout)
		replicaPool, replicaErr := openPool(pingCtx, host, cfg, readMaxConns)
		cancel()
		if replicaErr != nil {
			slog.WarnContext(ctx, "read replica unavailable at startup; skipping host",
				"operation", "db.open_replica",
				"replica_host", host,
				"error", replicaErr,
			)
			continue
		}
		replicas = append(replicas, replicaPool)
	}

	return &PoolSet{
		Primary:  primary,
		Replicas: replicas,
	}, nil
}

func openPool(ctx context.Context, host string, cfg *config.Config, maxConns int) (*pgxpool.Pool, error) {
	dsn := buildDSN(host, cfg)

	poolConfig, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse postgres config: %w", err)
	}
	if maxConns > 0 && maxConns <= math.MaxInt32 {
		poolConfig.MaxConns = int32(maxConns)
	}

	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return nil, fmt.Errorf("open postgres pool: %w", err)
	}

	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres (%s): %w", host, err)
	}

	return pool, nil
}

func buildDSN(host string, cfg *config.Config) string {
	u := &url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(cfg.DBUser, cfg.DBPassword),
		Host:   net.JoinHostPort(host, strconv.Itoa(cfg.DBPort)),
		Path:   cfg.DBName,
	}
	return u.String()
}
