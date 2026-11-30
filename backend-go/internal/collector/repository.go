package collector

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"aihot/backend-go/internal/config"
	"aihot/backend-go/internal/model"
	"aihot/backend-go/internal/sourcenaming"
	"aihot/backend-go/internal/sourceschedule"
	"github.com/jackc/pgx/v5/pgxpool"
	"gorm.io/gorm"
)

// Repository owns source scheduling and fetch-run persistence. It retains a pgx
// connection only for the PostgreSQL advisory lock that spans HTTP fetches.
type Repository struct {
	orm      *gorm.DB
	pool     *pgxpool.Pool
	schedule config.SourceSchedule
}

/** NewRepository creates a collector repository with the platform's source policy. */
func NewRepository(orm *gorm.DB, pool *pgxpool.Pool, schedule config.SourceSchedule) *Repository {
	return &Repository{
		orm:      orm,
		pool:     pool,
		schedule: schedule,
	}
}

type sourceRun struct {
	conn   *pgxpool.Conn
	Source source
	RunID  int64
	JobID  *int64
	locked []string
	Skip   bool
	Force  bool
}

var sourceIsActive = `enabled AND (EXISTS (
	SELECT 1 FROM user_source_subscriptions u WHERE u.source_id=sources.id AND u.enabled
) OR (` + sourceschedule.RecommendationFeedSQL("sources") + `))`

/** recommendationFeeds supplies the same URL list to all source scheduler queries. */
func (r *Repository) recommendationFeeds() model.TextArray {
	return model.TextArray(r.schedule.RecommendationFeeds)
}

var sourceIsDue = sourceIsActive + " AND kind IN ('rss','web_list') AND (next_fetch_at IS NULL OR next_fetch_at <= now())"

// ErrSourceBusy requests another attempt without changing the source's plan.
var ErrSourceBusy = errors.New("source is being collected")

// ErrAutomaticSourceDue lets a pending automatic check run before a manual one.
var ErrAutomaticSourceDue = errors.New("automatic source collection is due")

const manualFailureCooldown = time.Minute

/** DueSourceIDs finds active sources eligible for automatic collection. */
func (r *Repository) DueSourceIDs(ctx context.Context) ([]string, error) {
	var ids []string
	query := r.orm.WithContext(ctx).Model(&model.Source{}).Where(sourceIsDue, r.recommendationFeeds())
	err := query.Order("next_fetch_at NULLS FIRST, id").Limit(40).Pluck("id", &ids).Error
	if ids == nil {
		ids = []string{}
	}
	return ids, err
}

/** HasPendingColdStart finds enabled subscriptions still waiting for their initial articles. */
func (r *Repository) HasPendingColdStart(ctx context.Context, sourceID string) (bool, error) {
	var pending bool
	err := r.orm.WithContext(ctx).Raw(`SELECT EXISTS(SELECT 1 FROM user_source_subscriptions
		WHERE source_id=? AND enabled AND cold_start_pending AND activated_at>now()-interval '48 hours')`, sourceID).Row().Scan(&pending)
	return pending, err
}

/** ExistingIdentityKeys finds stored materials without exceeding PostgreSQL's parameter limit. */
func (r *Repository) ExistingIdentityKeys(ctx context.Context, identities []string) (map[string]bool, error) {
	existing := make(map[string]bool)
	for start := 0; start < len(identities); start += 500 {
		end := min(start+500, len(identities))
		var found []string
		if err := r.orm.WithContext(ctx).Model(&model.Article{}).Where("identity_key IN ?", identities[start:end]).Pluck("identity_key", &found).Error; err != nil {
			return nil, err
		}
		for _, identity := range found {
			existing[identity] = true
		}
	}
	return existing, nil
}

type storedDetail struct {
	Title       string     `gorm:"column:title"`
	PublishedAt *time.Time `gorm:"column:published_at"`
	Excerpt     *string    `gorm:"column:excerpt"`
	BodyText    *string    `gorm:"column:body_text"`
	Rules       *string    `gorm:"column:detail_rules"`
}

/** StoredDetails loads previously enriched article fields and their detail-rule version. */
func (r *Repository) StoredDetails(ctx context.Context, identities []string) (map[string]storedDetail, error) {
	out := make(map[string]storedDetail, len(identities))
	for start := 0; start < len(identities); start += 500 {
		end := min(start+500, len(identities))
		var rows []struct {
			IdentityKey string     `gorm:"column:identity_key"`
			Title       string     `gorm:"column:title"`
			PublishedAt *time.Time `gorm:"column:published_at"`
			Excerpt     *string    `gorm:"column:excerpt"`
			BodyText    *string    `gorm:"column:body_text"`
			Rules       *string    `gorm:"column:detail_rules"`
		}
		if err := r.orm.WithContext(ctx).Raw(`SELECT identity_key,title,published_at,excerpt,body_text,raw->'collectionDetail'->>'rules' AS detail_rules
			FROM articles WHERE identity_key IN ?`, identities[start:end]).Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			out[row.IdentityKey] = storedDetail{Title: row.Title, PublishedAt: row.PublishedAt, Excerpt: row.Excerpt, BodyText: row.BodyText, Rules: row.Rules}
		}
	}
	return out, nil
}

/** RecordDetailRules marks a successful detail-page read while preserving other raw article data. */
func (r *Repository) RecordDetailRules(ctx context.Context, articleID, sourceID, rules string) error {
	return r.orm.WithContext(ctx).Model(&model.Article{}).Where("id=? AND source_id=?", articleID, sourceID).Update("raw", gorm.Expr(`jsonb_set(
		CASE WHEN jsonb_typeof(raw)='object' THEN raw ELSE '{}'::jsonb END,
		'{collectionDetail}',
		(CASE WHEN jsonb_typeof(raw->'collectionDetail')='object' THEN raw->'collectionDetail' ELSE '{}'::jsonb END)||jsonb_build_object('rules',?::text),
		true
	)`, rules)).Error
}

/** BeginSourceRun claims a source and records the start or reuse of a fetch. */
func (r *Repository) BeginSourceRun(ctx context.Context, id string, force bool, jobID int64) (*sourceRun, bool, error) {
	conn, err := r.pool.Acquire(ctx)
	if err != nil {
		return nil, false, err
	}
	var locked bool
	err = conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtext($1)::bigint)`, "myhot:source:"+id).Scan(&locked)
	if err != nil || !locked {
		conn.Release()
		if err == nil {
			err = ErrSourceBusy
		}
		return nil, false, err
	}
	run := &sourceRun{
		conn:   conn,
		locked: []string{id},
		Force:  force,
	}
	if jobID > 0 {
		run.JobID = &jobID
	}
	err = r.orm.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return r.beginLockedRun(tx, id, run)
	})
	if err != nil || run.RunID == 0 {
		r.ReleaseSource(run)
		return nil, false, err
	}
	return run, true, nil
}

/** beginLockedRun checks the current plan and records a fetch while holding the source row lock. */
func (r *Repository) beginLockedRun(tx *gorm.DB, id string, run *sourceRun) error {
	if err := sourceschedule.Lock(tx, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if run.JobID != nil {
		var finished bool
		if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM fetch_runs WHERE river_job_id=? AND finished_at IS NOT NULL)`, *run.JobID).Row().Scan(&finished); err != nil || finished {
			return err
		}
	}

	var record struct {
		ID          string          `gorm:"column:id"`
		Kind        string          `gorm:"column:kind"`
		Mode        string          `gorm:"column:participation_mode"`
		Config      []byte          `gorm:"column:config"`
		Cursor      json.RawMessage `gorm:"column:cursor"`
		Interval    int             `gorm:"column:interval_minutes"`
		Failures    int             `gorm:"column:fail_count"`
		First       bool            `gorm:"column:first"`
		ReuseWindow int             `gorm:"column:reuse_window_minutes"`
		LastOK      *time.Time      `gorm:"column:last_ok_at"`
		CheckedAt   time.Time       `gorm:"column:checked_at"`
		Due         bool            `gorm:"column:due"`
	}
	query := tx.Model(&model.Source{}).
		Select("id,kind,participation_mode,config,cursor,interval_minutes,reuse_window_minutes,last_ok_at,fail_count,last_ok_at IS NULL AS first,clock_timestamp() AS checked_at,("+sourceIsDue+") AS due", r.recommendationFeeds()).
		Where("id = ?", id)
	if run.Force {
		query = query.Where("kind IN ('rss','web_list','x_search') AND EXISTS (SELECT 1 FROM user_source_subscriptions u WHERE u.source_id=sources.id)")
	} else {
		query = query.Where(sourceIsDue, r.recommendationFeeds())
	}
	result := query.Scan(&record)
	if result.Error != nil || result.RowsAffected == 0 {
		return result.Error
	}
	if run.Force && run.JobID != nil && record.Due {
		return ErrAutomaticSourceDue
	}
	run.Source = source{
		ID:       record.ID,
		Kind:     record.Kind,
		Mode:     record.Mode,
		Interval: record.Interval,
		LastOK:   record.LastOK,
		Failures: record.Failures,
		First:    record.First,
		Config:   settings{},
		Cursor:   settings{},
	}
	if err := json.Unmarshal(record.Config, &run.Source.Config); err != nil {
		return errors.New("source configuration is invalid")
	}
	if len(record.Cursor) > 0 && string(record.Cursor) != "null" {
		if err := json.Unmarshal(record.Cursor, &run.Source.Cursor); err != nil {
			return errors.New("source cursor is invalid")
		}
	}

	window := record.ReuseWindow
	if record.Kind != "x_search" {
		window = sourceschedule.ReuseWindow(window, r.schedule.ManualReuseWindow)
	}
	fetch := model.FetchRun{
		SourceID:   id,
		RiverJobID: run.JobID,
		Status:     "running",
	}

	// A reuse record never becomes a new origin for the freshness window.
	if run.Force && record.LastOK != nil && record.CheckedAt.Before(record.LastOK.Add(time.Duration(window)*time.Minute)) {
		fetch.Status = "skipped"
		fetch.Detail, _ = json.Marshal(map[string]any{"state": "reused", "checkedAt": record.LastOK})
		fetch.FinishedAt = &record.CheckedAt
	} else if run.Force && record.Kind != "x_search" {
		if err := markManualCooldown(tx, &fetch, record.CheckedAt); err != nil {
			return err
		}
	}
	run.Skip = fetch.FinishedAt != nil
	if err := tx.Create(&fetch).Error; err != nil {
		return err
	}
	run.RunID = fetch.ID
	return nil
}

/** markManualCooldown completes a request while the last manual failure's cooldown remains active. */
func markManualCooldown(tx *gorm.DB, fetch *model.FetchRun, checkedAt time.Time) error {
	var blocked bool
	err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM fetch_runs WHERE source_id=? AND status='failed'
		AND (detail->>'manualRetryAt')::timestamptz > ?)`, fetch.SourceID, checkedAt).Row().Scan(&blocked)
	if err == nil && blocked {
		message := "manual source collection is cooling down"
		fetch.Status = "failed"
		fetch.Error = &message
		fetch.FinishedAt = &checkedAt
		fetch.Detail = json.RawMessage(`{"state":"cooldown"}`)
	}
	return err
}

func (r *Repository) ReleaseSource(run *sourceRun) {
	if run == nil || run.conn == nil {
		return
	}
	unlockCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for i := len(run.locked) - 1; i >= 0; i-- {
		if _, err := run.conn.Exec(unlockCtx, `SELECT pg_advisory_unlock(hashtext($1)::bigint)`, "myhot:source:"+run.locked[i]); err != nil {
			// A session lock must never survive when its connection goes back to the pool.
			_ = run.conn.Conn().Close(context.Background())
			break
		}
	}
	run.conn.Release()
}

/** FinishFailure records the failed fetch and backs off the current automatic schedule. */
func (r *Repository) FinishFailure(ctx context.Context, run *sourceRun, found, created int, message string, retryAt *time.Time) error {
	updates := map[string]any{
		"last_fetch_at": gorm.Expr("now()"),
		"updated_at":    gorm.Expr("now()"),
	}
	runUpdates := map[string]any{
		"status":      "failed",
		"finished_at": gorm.Expr("now()"),
		"found_count": found,
		"new_count":   created,
		"error":       message,
	}
	if run.Force {
		if retryAt != nil {
			detail, _ := json.Marshal(map[string]time.Time{"manualRetryAt": *retryAt})
			runUpdates["detail"] = json.RawMessage(detail)
		}
	} else {
		updates["fail_count"] = gorm.Expr("fail_count + 1")
		updates["health"] = gorm.Expr("CASE WHEN NOT ("+sourceIsActive+") THEN 'paused' WHEN fail_count >= 2 THEN 'failing' ELSE 'degraded' END", r.recommendationFeeds())
		updates["last_error"] = message
		updates["next_fetch_at"] = gorm.Expr("CASE WHEN "+sourceIsActive+
			" THEN now() + greatest(?,least(interval_minutes * (fail_count + 2),360)) * interval '1 minute' END", r.recommendationFeeds(), r.schedule.AutoMinInterval)
	}
	return r.finishRun(ctx, run, updates, runUpdates, nil)
}

/** FinishSuccess records a validated upstream response and advances the current schedule. */
func (r *Repository) FinishSuccess(ctx context.Context, run *sourceRun, found, created int, cursorUpdates map[string]string, notModified bool, userID int64, detail json.RawMessage, receiptIDs []int64) error {
	cursor := gorm.Expr("COALESCE(cursor,'{}'::jsonb)||jsonb_build_object('goCollectedAt',now(),'initializedAt',coalesce(nullif(cursor->>'initializedAt',''),now()::text))")
	if notModified {
		cursor = gorm.Expr("COALESCE(cursor,'{}'::jsonb)||jsonb_build_object('goCollectedAt',now(),'initializedAt',coalesce(nullif(cursor->>'initializedAt',''),now()::text),'rssETag',coalesce(?,cursor->>'rssETag'),'rssLastModified',coalesce(?,cursor->>'rssLastModified'),'rssURL',?::text,'rssResponseURL',?::text,'rssConfigHash',?::text,'detailRules',NULLIF(?,''),'detailPending',NULLIF(?,''))", nullable(cursorUpdates["rssETag"]), nullable(cursorUpdates["rssLastModified"]), cursorUpdates["rssURL"], cursorUpdates["rssResponseURL"], cursorUpdates["rssConfigHash"], cursorUpdates["detailRules"], cursorUpdates["detailPending"])
	} else if len(cursorUpdates) > 0 {
		cursor = gorm.Expr("COALESCE(cursor,'{}'::jsonb)||jsonb_build_object('goCollectedAt',now(),'initializedAt',coalesce(nullif(cursor->>'initializedAt',''),now()::text),'rssETag',NULLIF(?,''),'rssLastModified',NULLIF(?,''),'rssURL',?::text,'rssResponseURL',?::text,'rssConfigHash',?::text,'rssTitle',?::text,'detailRules',NULLIF(?,''),'detailPending',NULLIF(?,''))", cursorUpdates["rssETag"], cursorUpdates["rssLastModified"], cursorUpdates["rssURL"], cursorUpdates["rssResponseURL"], cursorUpdates["rssConfigHash"], cursorUpdates["rssTitle"], cursorUpdates["detailRules"], cursorUpdates["detailPending"])
	}
	updates := map[string]any{
		"last_fetch_at": gorm.Expr("now()"),
		"last_ok_at":    gorm.Expr("now()"),
		"cursor":        cursor,
		"updated_at":    gorm.Expr("now()"),
	}
	if !run.Force {
		updates["fail_count"] = 0
		updates["health"] = gorm.Expr("CASE WHEN "+sourceIsActive+" THEN 'ok' ELSE 'paused' END", r.recommendationFeeds())
		updates["last_error"] = nil
		updates["next_fetch_at"] = gorm.Expr("CASE WHEN "+sourceIsActive+" THEN now() + interval_minutes * interval '1 minute' END", r.recommendationFeeds())
	}
	runUpdates := map[string]any{
		"status":      "ok",
		"finished_at": gorm.Expr("now()"),
		"found_count": found,
		"new_count":   created,
	}
	if len(detail) > 0 {
		runUpdates["detail"] = gorm.Expr("?::jsonb", string(detail))
	}
	return r.finishRun(ctx, run, updates, runUpdates, func(tx *gorm.DB) error {
		if err := sourcenaming.RecordCollection(tx, run.Source.ID, userID); err != nil {
			return err
		}
		return completeReceipts(tx, receiptIDs)
	})
}

/** finishRun saves both records against the plan committed by subscription changes. */
func (r *Repository) finishRun(ctx context.Context, run *sourceRun, sourceUpdates, runUpdates map[string]any, after func(*gorm.DB) error) error {
	return r.orm.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := sourceschedule.Lock(tx, run.Source.ID); err != nil {
			return err
		}
		if err := tx.Model(&model.Source{}).Where("id = ?", run.Source.ID).Updates(sourceUpdates).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.FetchRun{}).Where("id = ?", run.RunID).Updates(runUpdates).Error; err != nil {
			return err
		}
		if after != nil {
			return after(tx)
		}
		return nil
	})
}

func nullable(value string) any {
	if value == "" {
		return nil
	}
	return value
}
