package repository

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/Onyekachukwu-Nweke/berth/internal/usecase"
)

// UsageSQL keeps container usage in Postgres, one row per deployment service per
// bucket at each level of detail. It satisfies usecase.UsageStore.
type UsageSQL struct {
	db *sql.DB
}

var _ usecase.UsageStore = (*UsageSQL)(nil)

// NewUsageSQL returns a Postgres-backed usage store over an open db.
func NewUsageSQL(db *sql.DB) *UsageSQL {
	return &UsageSQL{db: db}
}

// addUsage adds one point to one bucket. Times and CPU add up; peaks keep the
// highest; the limit is the latest.
const addUsage = `INSERT INTO container_usage
	(resolution, deployment_id, service, bucket, seconds, cpu_seconds, cpu_peak, mem_byte_seconds, mem_peak, mem_limit)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
	ON CONFLICT (resolution, deployment_id, service, bucket) DO UPDATE SET
		seconds          = container_usage.seconds + excluded.seconds,
		cpu_seconds      = container_usage.cpu_seconds + excluded.cpu_seconds,
		cpu_peak         = GREATEST(container_usage.cpu_peak, excluded.cpu_peak),
		mem_byte_seconds = container_usage.mem_byte_seconds + excluded.mem_byte_seconds,
		mem_peak         = GREATEST(container_usage.mem_peak, excluded.mem_peak),
		mem_limit        = excluded.mem_limit`

// RecordUsage adds every point to its bucket at every level, in one transaction,
// so the levels never disagree.
func (s *UsageSQL) RecordUsage(ctx context.Context, points []usecase.UsagePoint) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin usage: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, addUsage)
	if err != nil {
		return fmt.Errorf("prepare usage: %w", err)
	}
	defer func() { _ = stmt.Close() }()

	for _, p := range points {
		if p.Seconds <= 0 {
			continue
		}
		cores := p.CPUSeconds / p.Seconds
		mem := int64(min(p.MemBytes, 1<<62))
		limit := int64(min(p.MemLimit, 1<<62))
		for _, res := range usecase.UsageResolutions {
			if _, err := stmt.ExecContext(ctx, string(res), p.DeploymentID, p.Service, res.Bucket(p.At),
				p.Seconds, p.CPUSeconds, cores, float64(p.MemBytes)*p.Seconds, mem, limit); err != nil {
				return fmt.Errorf("record usage: %w", err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit usage: %w", err)
	}
	return nil
}

// PruneUsage deletes each named level's buckets that start before its cutoff.
func (s *UsageSQL) PruneUsage(ctx context.Context, before map[usecase.UsageResolution]time.Time) error {
	for res, cutoff := range before {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM container_usage WHERE resolution = $1 AND bucket < $2`, string(res), cutoff); err != nil {
			return fmt.Errorf("prune %s usage: %w", res, err)
		}
	}
	return nil
}
