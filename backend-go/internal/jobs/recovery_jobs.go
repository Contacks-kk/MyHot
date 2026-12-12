package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"aihot/backend-go/internal/provider"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

/** SetRecoveryRedis shares the circuit state with the authenticated status API. */
func (s *Service) SetRecoveryRedis(client *redis.Client) {
	s.gate.client = client
}

/** personalOpts keeps one active job per user and article or screening batch. */
func personalOpts(info RecoveryInfo, priority int) *river.InsertOpts {
	opts := &river.InsertOpts{
		Priority:    priority,
		MaxAttempts: 32,
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: []rivertype.JobState{rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled},
		},
	}
	if info.Deferred || info.OriginalID > 0 {
		opts.Priority = 4
	}
	if info.Deferred {
		opts.ScheduledAt = nextBudget(time.Now())
	}
	return opts
}

/** persistPaid retries only the local write after receiving a paid response. */
func persistPaid(ctx context.Context, save func() error) error {
	if err := save(); err == nil {
		return nil
	}
	if ctx.Err() == nil && save() == nil {
		return nil
	}
	return &permanentJobError{cause: errUncertain}
}

/** saveScreening commits a valid selection and the child jobs in one transaction. */
func (r *Repository) saveScreening(ctx context.Context, client *river.Client[pgx.Tx], id int64, usage provider.Usage, children []ArticleArgs) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		raw, err := json.Marshal(usage)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE user_model_call_receipts SET status='completed',usage=$2,error=NULL,completed_at=now() WHERE id=$1 AND status='pending'`, id, raw)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		for _, child := range children {
			if _, err = client.InsertTx(ctx, tx, child, personalOpts(child.RecoveryInfo, 3)); err != nil {
				return err
			}
		}
		return nil
	})
}

/** retryDeadline checks for an interrupted paid call before another worker can resend it. */
func (r *Repository) retryDeadline(ctx context.Context, id, user int64, items []TriageCandidate) (time.Time, error) {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ArticleID)
	}
	var until time.Time
	var unknown, complete bool
	var invalid int
	err := r.pool.QueryRow(ctx, `SELECT
  coalesce((SELECT max(coalesce(published_at,discovered_at))+interval '48 hours' FROM articles WHERE id=ANY($1::text[])),now()),
  coalesce(bool_or(status='pending' OR error LIKE '%持久化未完成%'),false),
  coalesce(bool_or(status='completed'),false),
  count(*) FILTER (WHERE error LIKE '模型输出%' OR error LIKE '模型初筛%' OR error LIKE '%JSON%')
  FROM user_model_call_receipts WHERE user_id=$2 AND purpose='article'
   AND created_at>=now()-interval '49 hours' AND logical_key LIKE $3
   AND (article_id IS NULL OR article_id=ANY($1::text[]))`, ids, user, fmt.Sprintf("%%:job:%d:attempt:%%", id)).Scan(&until, &unknown, &complete, &invalid)
	if err != nil {
		return until, err
	}
	if unknown {
		return until, &permanentJobError{cause: errUncertain}
	}
	if complete {
		return time.Time{}, nil
	}
	if invalid >= 2 {
		return until, &permanentJobError{cause: errors.New("模型输出连续无效")}
	}
	return until, nil
}

// The group and its children are inserted in one transaction. The group remains
// addressable while children run, even when a retry crosses midnight.
type RecoveryArgs struct {
	UserID  int64   `json:"userId"`
	TaskIDs []int64 `json:"taskIds"`
}

/** Kind identifies a private recovery group in River. */
func (RecoveryArgs) Kind() string { return "myhot_personal_recovery" }

type RecoveryWorker struct {
	river.WorkerDefaults[RecoveryArgs]
	Service *Service
}

/** Work keeps the group available until all dependent tasks have settled. */
func (w *RecoveryWorker) Work(ctx context.Context, j *river.Job[RecoveryArgs]) error {
	p, err := w.Service.RecoveryProgress(ctx, j.Args.UserID, j.ID)
	if err != nil {
		return err
	}
	if p.Pending > 0 && time.Since(j.CreatedAt) < 49*time.Hour {
		return river.JobSnooze(time.Minute)
	}
	return nil
}

/** child inherits consent but a deferred parent has already waited for its slot. */
func (info RecoveryInfo) child() RecoveryInfo {
	info.Deferred = false
	return info
}
