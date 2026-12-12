package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

type recoveryReader interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

type recoveryRecord struct {
	ID        int64
	PaidID    int64
	Kind      string
	State     string
	Created   time.Time
	Scheduled time.Time
	FailureAt *time.Time
	Status    string
	Reason    string
	Raw       []byte
	Items     []RecoveryArticle
}

// A receipt belongs to a single worker attempt. Only the last attempt of a
// given job is relevant. A successful screening must suppress older failures,
// including candidates it deliberately did not select.
const recoverySQL = `WITH receipts AS MATERIALIZED (
 SELECT DISTINCT ON (job) * FROM (
  SELECT substring(logical_key from ':job:([0-9]+):attempt:') AS job,
    id,status,error,created_at,article_id FROM user_model_call_receipts
  WHERE user_id=$1 AND purpose='article' AND created_at>=now()-interval '49 hours'
 ) AS calls WHERE job IS NOT NULL ORDER BY job,id DESC
), jobs AS MATERIALIZED (
 SELECT j.id,j.kind,j.state::text,j.created_at,j.scheduled_at,j.args,
  coalesce(j.args->>'articleId',j.args->>'batchKey') AS ref,
  coalesce(r.status,prior.status) AS status,coalesce(r.error,prior.error) AS error,
  coalesce(r.created_at,prior.created_at) AS failed_at,coalesce(prior.job::bigint,j.id) AS paid_id
 FROM river_job j LEFT JOIN receipts r ON r.job=j.id::text
 LEFT JOIN receipts prior ON r.job IS NULL AND prior.job=j.args->>'originalId'
  AND prior.article_id IS NOT DISTINCT FROM (j.args->>'articleId')
  AND j.state IN ('completed','cancelled','discarded') AND prior.status='failed'
  AND (j.args->>'modelVersion')::int<>(SELECT config_version FROM user_model_configs WHERE user_id=$1)
 WHERE j.kind IN ('myhot_personal_article','myhot_personal_triage')
  AND j.args->>'userId'=$1::bigint::text AND j.created_at>=now()-interval '49 hours'
), latest AS (
 SELECT DISTINCT ON (kind,ref) * FROM jobs ORDER BY kind,ref,id DESC
)
SELECT j.id,j.paid_id,j.kind,j.state,j.created_at,j.scheduled_at,j.failed_at,coalesce(j.status,''),coalesce(j.error,''),j.args,
 jsonb_agg(jsonb_build_object('articleId',a.id,'title',a.title,'source',sub.name,'expiresAt',coalesce(a.published_at,a.discovered_at)+interval '48 hours') ORDER BY item.n)
 FROM latest j
 CROSS JOIN LATERAL jsonb_array_elements(coalesce(j.args->'items',jsonb_build_array(j.args))) WITH ORDINALITY AS item(v,n)
 JOIN articles a ON a.id=item.v->>'articleId' AND a.revision=(item.v->>'revision')::int
 JOIN article_discoveries d ON d.article_id=a.id AND d.source_id=item.v->>'sourceId'
 JOIN user_source_subscriptions sub ON sub.source_id=d.source_id AND sub.user_id=$1 AND sub.enabled
 JOIN user_accounts u ON u.id=sub.user_id AND u.verified_at IS NOT NULL
 LEFT JOIN user_interests i ON i.user_id=u.id
 WHERE coalesce(a.published_at,a.discovered_at) BETWEEN now()-interval '48 hours' AND now()
  AND sub.activated_at<=least(j.created_at,to_timestamp(nullif(j.args->>'originalTime','')::bigint/1000000.0))
  AND NOT EXISTS (SELECT FROM user_model_call_receipts done WHERE j.kind='myhot_personal_triage'
   AND done.user_id=$1 AND done.status='completed' AND done.purpose='article' AND done.created_at>=j.created_at
   AND split_part(done.logical_key,':',3)=j.args->>'batchKey' AND done.logical_key LIKE 'triage:%')
  AND (coalesce((item.v->>'coldStart')::boolean,false) OR (NOT a.backfill AND d.discovered_at>=sub.activated_at))
  AND coalesce(i.preference_version,1)=(j.args->>'preferenceVersion')::int
  AND NOT EXISTS (SELECT FROM user_article_results x WHERE x.user_id=u.id AND x.article_id=a.id)
  AND (j.status IN ('pending','failed') OR (j.state IN ('available','running','scheduled','retryable','pending')
   AND (j.args ? 'groupId' OR j.args ? 'deferred' OR j.scheduled_at>now()+interval '5 seconds')))
  AND NOT EXISTS (SELECT FROM jobs newer WHERE newer.id>j.id AND
    (newer.args->>'originalId'=j.id::text OR newer.args->>'articleId'=a.id OR
     newer.args->'items' @> jsonb_build_array(jsonb_build_object('articleId',a.id))))
 GROUP BY j.id,j.paid_id,j.kind,j.state,j.created_at,j.scheduled_at,j.failed_at,j.status,j.error,j.args
 ORDER BY j.id DESC`

/** records reads only the signed-in user's eligible attempts and surviving candidates. */
func (r *Repository) records(ctx context.Context, q recoveryReader, user int64) ([]recoveryRecord, error) {
	rows, err := q.Query(ctx, recoverySQL, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []recoveryRecord
	for rows.Next() {
		var row recoveryRecord
		var raw []byte
		if err = rows.Scan(&row.ID, &row.PaidID, &row.Kind, &row.State, &row.Created, &row.Scheduled, &row.FailureAt, &row.Status, &row.Reason, &row.Raw, &raw); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(raw, &row.Items); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

/** lockRecovery serializes concurrent confirmations with the user's saved model version. */
func (r *Repository) lockRecovery(ctx context.Context, user int64, version int, fn func(pgx.Tx, []recoveryRecord) error) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var actual int
		err := tx.QueryRow(ctx, `SELECT config_version FROM user_model_configs WHERE user_id=$1 FOR UPDATE`, user).Scan(&actual)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && actual != version {
			return ErrModelChanged
		}
		if err != nil {
			return err
		}
		rows, err := r.records(ctx, tx, user)
		if err != nil {
			return err
		}
		return fn(tx, rows)
	})
}

/** progress counts only committed personal results, including children of screening jobs. */
func (r *Repository) progress(ctx context.Context, user, id int64) (RecoveryProgress, error) {
	var out RecoveryProgress
	err := r.pool.QueryRow(ctx, `SELECT
 count(*) FILTER(WHERE child.state IN ('running','pending','retryable','scheduled','available')),
 count(DISTINCT result.article_id),
 count(*) FILTER(WHERE child.state IN ('discarded','cancelled'))
 FROM river_job parent
 LEFT JOIN river_job child ON child.args->>'groupId'=parent.id::text AND child.args->>'userId'=parent.args->>'userId'
 AND child.kind IN ('myhot_personal_article','myhot_personal_triage') AND child.created_at>=parent.created_at
 LEFT JOIN user_article_results result ON result.user_id=$1 AND result.article_id=child.args->>'articleId'
 WHERE parent.kind='myhot_personal_recovery' AND parent.id=$2 AND parent.args->>'userId'=$1::bigint::text
 GROUP BY parent.id`, user, id).Scan(&out.Pending, &out.Succeeded, &out.Failed)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrRecoveryMissing
	}
	return out, err
}

/** health reads delivery outcomes separately from tests and counts every budget reservation. */
func (r *Repository) health(ctx context.Context, user int64, start time.Time) (ModelHealth, error) {
	var h ModelHealth
	var last string
	err := r.pool.QueryRow(ctx, `WITH recent AS (
 SELECT *,purpose IN ('article','daily') AS business FROM user_model_call_receipts
 WHERE user_id=$1 AND created_at>=now()-interval '24 hours'
 )
 SELECT coalesce((SELECT config_version FROM user_model_configs WHERE user_id=$1),0),
 coalesce((SELECT model FROM user_model_configs WHERE user_id=$1),''),
 coalesce((SELECT base_url FROM user_model_configs WHERE user_id=$1),''),
 count(*) FILTER(WHERE business AND created_at>=$2),
 count(*) FILTER(WHERE business AND status='completed'),
 count(*) FILTER(WHERE business AND status='failed'),
 max(completed_at) FILTER(WHERE business AND status='completed'),
 count(*) FILTER(WHERE purpose='connection_test' AND status='completed'),
 count(*) FILTER(WHERE purpose='connection_test' AND status='failed'),
 coalesce((SELECT error FROM recent WHERE business AND status='failed' ORDER BY id DESC LIMIT 1),''),
 coalesce((SELECT status='failed' FROM recent WHERE purpose='daily' ORDER BY id DESC LIMIT 1),false),
 coalesce((SELECT status FROM recent WHERE business AND created_at>=(SELECT updated_at FROM user_model_configs WHERE user_id=$1) AND status<>'pending' ORDER BY id DESC LIMIT 1),'unknown')
 FROM recent`, user, start).Scan(&h.Version, &h.Model, &h.Provider, &h.Used, &h.Succeeded, &h.Failed, &h.LastSuccess, &h.TestSucceeded, &h.TestFailed, &last, &h.DailyFailed, &h.State)
	h.LastError = safeReason(last)
	return h, err
}
