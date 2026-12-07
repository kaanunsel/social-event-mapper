package database

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kaanunsel/social-event-mapper/backend/internal/infrastructure/config"
)

func TestBuildDSN_EncodesSpecialPasswordCharacters(t *testing.T) {
	// given
	cfg := &config.Config{
		DBUser:     "postgres",
		DBPassword: "p@ss#word%123",
		DBPort:     5432,
		DBName:     "sem",
	}

	// when
	dsn := buildDSN("10.10.0.11", cfg)
	parsed, err := pgxpool.ParseConfig(dsn)

	// then
	if err != nil {
		t.Fatalf("pgxpool.ParseConfig() error = %v", err)
	}
	if parsed.ConnConfig.Host != "10.10.0.11" || parsed.ConnConfig.Port != 5432 {
		t.Fatalf("unexpected host/port: %s:%d", parsed.ConnConfig.Host, parsed.ConnConfig.Port)
	}
	if parsed.ConnConfig.Database != "sem" || parsed.ConnConfig.User != "postgres" {
		t.Fatalf("unexpected db/user: %s/%s", parsed.ConnConfig.Database, parsed.ConnConfig.User)
	}
	if parsed.ConnConfig.Password != "p@ss#word%123" {
		t.Fatalf("unexpected password: %q", parsed.ConnConfig.Password)
	}
}

func TestPoolSetClose_HandlesNilSafely(t *testing.T) {
	// given
	var nilSet *PoolSet
	emptySet := &PoolSet{}

	// when / then
	nilSet.Close()
	emptySet.Close()
}
