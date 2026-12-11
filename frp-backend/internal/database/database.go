package database

import (
	"fmt"
	"os"
	"strings"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	_ "modernc.org/sqlite"

	"ashan-frp/internal/config"
	"ashan-frp/internal/domain"
	"ashan-frp/internal/security"
)

func Open(cfg config.Config) (*gorm.DB, error) {
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return nil, err
	}

	dsn := cfg.DatabaseDSN
	separator := "?"
	if strings.Contains(dsn, "?") {
		separator = "&"
	}
	dsn += separator + "_journal_mode=WAL&_busy_timeout=5000"

	db, err := gorm.Open(sqlite.New(sqlite.Config{DriverName: "sqlite", DSN: dsn}), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Warn),
	})
	if err != nil {
		return nil, err
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, err
	}
	// SQLite serializes writes. A single shared connection prevents concurrent
	// session last-used updates from causing transient authentication failures.
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)

	if err := db.AutoMigrate(
		&domain.Account{},
		&domain.AuthToken{},
		&domain.UpstreamCredential{},
		&domain.Node{},
		&domain.Tunnel{},
		&domain.Job{},
		&domain.Event{},
		&domain.AuditLog{},
		&domain.Snapshot{},
		&domain.SyncState{},
		&domain.Setting{},
		&domain.WebsiteMapping{},
	); err != nil {
		return nil, err
	}
	if err := createQueryIndexes(db); err != nil {
		return nil, err
	}

	// Normalise legacy tunnel names to the charset ChmlFrp now accepts.
	// Two defects are repaired: a stored "[ashan-frp]" prefix (upstream never used
	// one, and POST /update_tunnel rejects it during failover) and characters
	// outside [A-Za-z0-9_] (which make POST /create_tunnel fail with 400).
	if err := normalizeTunnelNames(db); err != nil {
		return nil, err
	}

	return db, nil
}

// createQueryIndexes adds indexes for repository query shapes not covered by primary keys.
// CREATE INDEX IF NOT EXISTS keeps startup safe for existing databases and retries.
func createQueryIndexes(db *gorm.DB) error {
	for _, statement := range []string{
		`CREATE INDEX IF NOT EXISTS idx_jobs_status_created_at ON jobs(status, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_jobs_target_type_created_at ON jobs(target_type, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_jobs_target_id_created_at ON jobs(target_id, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_logs_request_id ON audit_logs(request_id)`,
	} {
		if err := db.Exec(statement).Error; err != nil {
			return err
		}
	}
	return nil
}

// It strips at most one leading "[ashan-frp]" marker (never a mid-string
// occurrence), filters the remainder through the shared sanitizer, and resolves
// collisions so two rows can never claim the same upstream name.
func normalizeTunnelNames(db *gorm.DB) error {
	var tunnels []domain.Tunnel
	if err := db.Select("id", "chmlfrp_tunnel_name").Find(&tunnels).Error; err != nil {
		return err
	}

	taken := make(map[string]string, len(tunnels))
	for _, t := range tunnels {
		if t.ChmlfrpTunnelName != "" {
			taken[t.ChmlfrpTunnelName] = t.ID
		}
	}

	for _, t := range tunnels {
		raw := t.ChmlfrpTunnelName
		if raw == "" {
			continue
		}
		cleaned := domain.SanitizeTunnelName(strings.TrimPrefix(raw, "[ashan-frp]"))
		if cleaned == raw {
			continue
		}
		base := cleaned
		for i := 2; ; i++ {
			owner, exists := taken[cleaned]
			if !exists || owner == t.ID {
				break
			}
			cleaned = fmt.Sprintf("%s_%d", base, i)
		}
		if err := db.Model(&domain.Tunnel{}).Where("id = ?", t.ID).
			Update("chmlfrp_tunnel_name", cleaned).Error; err != nil {
			return err
		}
		delete(taken, raw)
		taken[cleaned] = t.ID
	}
	return nil
}

func BootstrapAdmin(db *gorm.DB, cfg config.Config) (*domain.Account, error) {
	var count int64
	if err := db.Model(&domain.Account{}).Count(&count).Error; err != nil {
		return nil, err
	}
	if count > 0 {
		return nil, nil
	}

	hash, err := security.HashPassword(cfg.BootstrapPassword)
	if err != nil {
		return nil, err
	}
	account := domain.Account{
		ID:            domain.NewID("acc"),
		LoginName:     cfg.BootstrapUsername,
		DisplayName:   "Administrator",
		PasswordHash:  hash,
		Role:          "super_admin",
		MustChangePwd: true,
	}
	if err := db.Create(&account).Error; err != nil {
		return nil, err
	}
	return &account, nil
}
