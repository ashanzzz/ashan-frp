package database

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"ashan-frp/internal/config"
	"ashan-frp/internal/domain"
	"ashan-frp/internal/security"
)

func TestOpenCreatesQueryIndexesIdempotently(t *testing.T) {
	dataDir := t.TempDir()
	cfg := config.Config{DataDir: dataDir, DatabaseDSN: "file:" + filepath.Join(dataDir, "state.db")}
	db, err := Open(cfg)
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	var names []string
	require.NoError(t, db.Raw("SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name = 'jobs'").Scan(&names).Error)
	assert.Contains(t, names, "idx_jobs_status_created_at")
	assert.Contains(t, names, "idx_jobs_target_type_created_at")
	assert.Contains(t, names, "idx_jobs_target_id_created_at")
	require.NoError(t, createQueryIndexes(db))
	var count int
	require.NoError(t, db.Raw("SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND tbl_name = 'jobs' AND name LIKE 'idx_jobs_%_created_at'").Scan(&count).Error)
	assert.Equal(t, 3, count)
}

// TestListJobsQueryPlansUseFilterIndexes is the regression evidence for the
// indexes created by createQueryIndexes. The statements mirror the SQL GORM
// emits for Repository.ListJobs (verified: `SELECT * FROM `jobs` WHERE status =
// ? ORDER BY created_at DESC LIMIT 100`), so the planner sees the production
// query shape. Only the single-predicate shapes are asserted: the schema has
// single-column-leading indexes only, so a combined status+target filter can use
// at most one of them and the planner's pick depends on data and statistics.
// The test therefore does not claim to explain all observed production latency.
func TestListJobsQueryPlansUseFilterIndexes(t *testing.T) {
	dataDir := t.TempDir()
	cfg := config.Config{DataDir: dataDir, DatabaseDSN: "file:" + filepath.Join(dataDir, "state.db")}
	db, err := Open(cfg)
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })

	cases := []struct {
		name  string
		query string
		index string
	}{
		{"status", "SELECT * FROM jobs WHERE status = ? ORDER BY created_at DESC LIMIT 100", "idx_jobs_status_created_at"},
		{"target_type", "SELECT * FROM jobs WHERE target_type = ? ORDER BY created_at DESC LIMIT 100", "idx_jobs_target_type_created_at"},
		{"target_id", "SELECT * FROM jobs WHERE target_id = ? ORDER BY created_at DESC LIMIT 100", "idx_jobs_target_id_created_at"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := explainQueryPlan(t, db, tc.query, "probe")
			t.Logf("%s -> %s", tc.query, plan)
			assert.Contains(t, plan, "USING INDEX "+tc.index)
			assert.NotContains(t, plan, "TEMP B-TREE")
		})
	}

	// Combined filter: documented limitation, not a guarantee. SQLite can use
	// only one index here, so the remaining predicates are applied as residual
	// filters over that index's rows. Assert only that the plan stays index-backed
	// rather than degenerating into a full table scan.
	t.Run("combined_filter", func(t *testing.T) {
		plan := explainQueryPlan(t, db,
			"SELECT * FROM jobs WHERE status = ? AND target_type = ? AND target_id = ? ORDER BY created_at DESC LIMIT 100",
			"queued", "tunnel", "tun_probe")
		t.Logf("combined filter plan (one index only, other predicates are residual filters): %s", plan)
		assert.Contains(t, plan, "USING INDEX idx_jobs_")
	})

	// Unfiltered ListJobs (dashboard call) has no predicate to index on, so it
	// still scans and sorts. Recorded for transparency, deliberately not asserted
	// as expected behaviour.
	t.Run("no_filter_observed", func(t *testing.T) {
		plan := explainQueryPlan(t, db, "SELECT * FROM jobs ORDER BY created_at DESC LIMIT 100")
		t.Logf("unfiltered ListJobs plan (remaining gap, not covered by these indexes): %s", plan)
	})
}

// explainQueryPlan returns the concatenated SQLite query plan details for query.
func explainQueryPlan(t *testing.T, db *gorm.DB, query string, args ...any) string {
	t.Helper()
	var rows []struct {
		ID      int    `gorm:"column:id"`
		Parent  int    `gorm:"column:parent"`
		NotUsed int    `gorm:"column:notused"`
		Detail  string `gorm:"column:detail"`
	}
	require.NoError(t, db.Raw("EXPLAIN QUERY PLAN "+query, args...).Scan(&rows).Error)
	require.NotEmpty(t, rows)
	details := make([]string, 0, len(rows))
	for _, row := range rows {
		details = append(details, row.Detail)
	}
	return strings.Join(details, " | ")
}

func TestOpenAndBootstrapAdminDoesNotOverwriteExistingAccount(t *testing.T) {
	dataDir := t.TempDir()
	cfg := config.Config{
		DataDir:           dataDir,
		DatabaseDSN:       "file:" + filepath.Join(dataDir, "state.db"),
		BootstrapUsername: "admin",
		BootstrapPassword: "initial-password",
	}
	db, err := Open(cfg)
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	assert.Equal(t, 1, sqlDB.Stats().MaxOpenConnections)
	created, err := BootstrapAdmin(db, cfg)
	require.NoError(t, err)
	require.NotNil(t, created)
	assert.True(t, security.VerifyPassword("initial-password", created.PasswordHash))

	cfg.BootstrapPassword = "replacement-password"
	createdAgain, err := BootstrapAdmin(db, cfg)
	require.NoError(t, err)
	assert.Nil(t, createdAgain)

	var saved domain.Account
	require.NoError(t, db.Where("login_name = ?", "admin").First(&saved).Error)
	assert.True(t, security.VerifyPassword("initial-password", saved.PasswordHash))
	assert.False(t, security.VerifyPassword("replacement-password", saved.PasswordHash))
	assert.True(t, db.Migrator().HasTable(&domain.Event{}))
}
