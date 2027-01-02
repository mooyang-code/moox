package pipeline

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/mooyang-code/moox/modules/factor/internal/storageio"
	"github.com/mooyang-code/moox/packages/avoidwindow"
)

func (r *Runner) Write(ctx context.Context, plan Plan, target time.Time, rows []storageio.ResultRow, batchSize int) error {
	if r == nil || r.store == nil {
		return fmt.Errorf("factor Storage store is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if len(rows) == 0 {
		return nil
	}
	if batchSize <= 0 {
		batchSize = r.cfg.WriteBatchRows
	}
	if batchSize <= 0 {
		batchSize = 1000
	}
	retries := r.cfg.WriteRetries
	if retries <= 0 {
		retries = 3
	}
	for start := 0; start < len(rows); start += batchSize {
		end := start + batchSize
		if end > len(rows) {
			end = len(rows)
		}
		batch := rows[start:end]
		if err := r.writeBatch(ctx, plan, batch, retries); err != nil {
			return fmt.Errorf("write factor result rows %d:%d: %w", start, end, err)
		}
	}
	return nil
}

// writeBatch retries only transient failures. A permanent Storage rejection
// (for example a column missing from the result dataset) would fail identically
// on every attempt, so it is returned without the ErrInfra marker and the caller
// does not redeliver the period indefinitely. Context cancellation (e.g. pause
// or shutdown) is also returned directly without ErrInfra so callers do not
// enter retry backoff.
func (r *Runner) writeBatch(ctx context.Context, plan Plan, batch []storageio.ResultRow, retries int) error {
	var lastErr error
	for attempt := 1; attempt <= retries; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		// 补算带着避让规则（avoidwindow.WithSpec）时，在策略收线前后的窗口里先等；实时计算的 ctx 里没有，不等。
		if err := avoidwindow.WaitContext(ctx); err != nil {
			return err
		}
		lastErr = r.store.WriteRows(ctx, plan.Task.SpaceID, plan.Task.ResultDatasetID, batch)
		if lastErr == nil {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !errors.Is(lastErr, storageio.ErrInfra) {
			return lastErr
		}
		if attempt == retries || r.cfg.WriteRetryBackoff <= 0 {
			continue
		}
		timer := time.NewTimer(time.Duration(attempt) * r.cfg.WriteRetryBackoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return fmt.Errorf("after %d attempts: %w", retries, lastErr)
}
