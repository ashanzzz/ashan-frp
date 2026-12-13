package database

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
