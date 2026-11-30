package usersources

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"aihot/backend-go/internal/config"
	"aihot/backend-go/internal/materials"
	"aihot/backend-go/internal/mediaurl"
	"aihot/backend-go/internal/model"
	"aihot/backend-go/internal/sourcenaming"
	"aihot/backend-go/internal/sourceschedule"
	"aihot/backend-go/internal/tagging"

	"gorm.io/gorm"
)

var ErrNotFound = errors.New("source subscription not found")
var ErrInvalid = errors.New("invalid source subscription")
var ErrAlreadySubscribed = errors.New("source is already subscribed by this user")

type MaterialWriter interface {
	Store(context.Context, materials.Input) (materials.Result, error)
}

type Service struct {
	db               *gorm.DB
	materials        MaterialWriter
	enqueue          func(context.Context, string, string, int64) (int64, error)
	enqueueInitial   func(context.Context, string) error
	enqueuePersonal  func(context.Context) error
	collectEnabled   bool
	schedule         config.SourceSchedule
	imageProxySecret string
}

/** NewService creates a new usersources service. */
func NewService(db *gorm.DB, schedule config.SourceSchedule) *Service {
	return &Service{
		db:       db,
		schedule: schedule,
	}
}

/** SetMaterials configures the materials writer for direct article ingestion. */
func (s *Service) SetMaterials(materials MaterialWriter) {
	s.materials = materials
}

/** SetImageProxySecret configures same-origin delivery of stored source icons. */
func (s *Service) SetImageProxySecret(secret string) {
	s.imageProxySecret = secret
}

/** SetEnqueuer configures the background job enqueuer function. */
func (s *Service) SetEnqueuer(enqueue func(context.Context, string, string, int64) (int64, error)) {
	s.enqueue = enqueue
}

/** SetInitialEnqueuer connects new sources to the regular collection queue. */
func (s *Service) SetInitialEnqueuer(enqueue func(context.Context, string) error) {
	s.enqueueInitial = enqueue
}

/** SetPersonalScanEnqueuer connects first follows to the existing personal scanner. */
func (s *Service) SetPersonalScanEnqueuer(enqueue func(context.Context) error) {
	s.enqueuePersonal = enqueue
}

/** prepareFirstHot wakes the scanner or joins a shared check after the subscription commits. */
func (s *Service) prepareFirstHot(ctx context.Context, userID int64, sub Subscription) {
	if !sub.Enabled || (sub.Kind != "rss" && sub.Kind != "web_list") {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := s.enqueueFirstHot(ctx, userID, sub); err != nil {
		log.Printf("first source content deferred to scan source_id=%q: %v", sub.SourceID, err)
	}
}

/** enqueueFirstHot prefers eligible stored articles and avoids duplicating an in-flight check. */
func (s *Service) enqueueFirstHot(ctx context.Context, userID int64, sub Subscription) error {
	var hasArticles, fetching, due bool
	err := s.db.WithContext(ctx).Raw(`SELECT
		EXISTS(SELECT 1 FROM article_discoveries ad JOIN articles a ON a.id=ad.article_id
			WHERE ad.source_id=s.id AND `+sourceschedule.ColdStartArticleWindow+`
			AND NOT EXISTS(SELECT 1 FROM user_article_results r WHERE r.user_id=? AND r.article_id=a.id)),
		EXISTS(SELECT 1 FROM river_job WHERE kind='myhot_collect_source' AND args @> jsonb_build_object('sourceId',s.id)
			AND state IN ('available','pending','running','retryable','scheduled')),
		s.next_fetch_at IS NULL OR s.next_fetch_at<=now()
		FROM sources s WHERE s.id=?`, userID, sub.SourceID).Row().Scan(&hasArticles, &fetching, &due)
	if err != nil {
		return err
	}
	if hasArticles {
		if s.enqueuePersonal != nil {
			return s.enqueuePersonal(ctx)
		}
		return nil
	}
	if !s.collectEnabled || fetching {
		return nil
	}
	if due && s.enqueueInitial != nil {
		return s.enqueueInitial(ctx, sub.SourceID)
	}
	if s.enqueue != nil {
		_, err = s.enqueue(ctx, sub.SourceID, sub.Kind, userID)
	}
	return err
}

/** SetCollectorEnabled updates collector enabled status flag. */
func (s *Service) SetCollectorEnabled(enabled bool) {
	s.collectEnabled = enabled
}

type Input struct {
	Kind               string `json:"kind,omitempty"`
	Name               string `json:"name"`
	NameInherited      *bool  `json:"nameInherited,omitempty"`
	URL                string `json:"url"`
	ItemSelector       string `json:"itemSelector,omitempty"`
	TitleSelector      string `json:"titleSelector,omitempty"`
	Enabled            *bool  `json:"enabled,omitempty"`
	FilterMode         string `json:"filterMode,omitempty"`
	IntervalMinutes    int    `json:"intervalMinutes"`
	ReuseWindowMinutes int    `json:"reuseWindowMinutes"`
}

type Subscription struct {
	ID                          int64           `json:"id"`
	SourceID                    string          `json:"sourceId"`
	Kind                        string          `json:"kind"`
	Name                        string          `json:"name"`
	NameInherited               bool            `json:"nameInherited"`
	UpdatedExisting             bool            `gorm:"-" json:"updatedExisting,omitempty"`
	URL                         string          `json:"url"`
	IconURL                     *string         `gorm:"column:icon_url" json:"iconUrl,omitempty"`
	ItemSelector                string          `json:"itemSelector,omitempty"`
	TitleSelector               string          `json:"titleSelector,omitempty"`
	Enabled                     bool            `json:"enabled"`
	ColdStartPending            bool            `json:"coldStartPending"`
	FilterMode                  string          `json:"filterMode"`
	IntervalMinutes             int             `json:"intervalMinutes"`
	ReuseWindowMinutes          int             `json:"reuseWindowMinutes"`
	EffectiveIntervalMinutes    int             `json:"effectiveIntervalMinutes"`
	EffectiveReuseWindowMinutes int             `json:"effectiveReuseWindowMinutes"`
	LastCheckedAt               *time.Time      `json:"lastCheckedAt"`
	NextFetchAt                 *time.Time      `json:"nextFetchAt"`
	Health                      string          `json:"health"`
	Tags                        model.TextArray `gorm:"column:tags" json:"tags"`
}

type FetchRequest struct {
	JobID  int64  `json:"jobId"`
	Status string `json:"status"`
}

type FetchItem struct {
	Title       string     `json:"title"`
	URL         string     `json:"url"`
	PublishedAt *time.Time `json:"publishedAt"`
}

type FetchResult struct {
	JobID      int64       `json:"jobId"`
	Status     string      `json:"status"`
	CheckedAt  *time.Time  `json:"checkedAt"`
	FoundCount int         `json:"foundCount"`
	NewCount   int         `json:"newCount"`
	Error      string      `json:"error,omitempty"`
	Items      []FetchItem `json:"items"`
}

type IngestInput struct {
	URL     string `json:"url"`
	Title   string `json:"title"`
	Text    string `json:"text,omitempty"`
	Excerpt string `json:"excerpt,omitempty"`
	Author  string `json:"author,omitempty"`
}

type IngestResult struct {
	ArticleID string `json:"articleId"`
	Created   bool   `json:"created"`
	Title     string `json:"title"`
	URL       string `json:"url"`
}

type ExploreItem struct {
	SourceID        string     `gorm:"column:source_id" json:"sourceId"`
	Name            string     `gorm:"column:name" json:"name"`
	Kind            string     `gorm:"column:kind" json:"kind"`
	URL             string     `gorm:"column:url" json:"url"`
	IconURL         *string    `gorm:"column:icon_url" json:"iconUrl,omitempty"`
	Health          string     `gorm:"column:health" json:"health"`
	SubscriberCount int64      `gorm:"column:subscriber_count" json:"subscriberCount"`
	ArticleCount    int64      `gorm:"column:article_count" json:"articleCount"`
	LastCheckedAt   *time.Time `gorm:"column:last_checked_at" json:"lastCheckedAt"`
	IsSubscribed    bool       `gorm:"column:is_subscribed" json:"isSubscribed"`
	SubscriptionID  int64      `gorm:"column:subscription_id" json:"subscriptionId,omitempty"`
}

type MatchedTagItem struct {
	LabelID      string `json:"labelId"`
	LabelName    string `json:"labelName"`
	ArticleCount int64  `json:"articleCount"`
}

type RecommendedSourceItem struct {
	SourceID        string           `json:"sourceId"`
	Name            string           `json:"name"`
	Kind            string           `json:"kind"`
	URL             string           `json:"url"`
	Health          string           `json:"health"`
	SubscriberCount int64            `json:"subscriberCount"`
	ArticleCount    int64            `json:"articleCount"`
	LastCheckedAt   *time.Time       `json:"lastCheckedAt"`
	IsSubscribed    bool             `json:"isSubscribed"`
	MatchedTags     []MatchedTagItem `json:"matchedTags"`
	Reason          string           `json:"reason"`
	Score           float64          `json:"score"`
}

type recommendQueryRow struct {
	SourceID            string     `gorm:"column:source_id"`
	Name                string     `gorm:"column:name"`
	Kind                string     `gorm:"column:kind"`
	URL                 string     `gorm:"column:url"`
	Health              string     `gorm:"column:health"`
	LastCheckedAt       *time.Time `gorm:"column:last_checked_at"`
	SubscriberCount     int64      `gorm:"column:subscriber_count"`
	ArticleCount        int64      `gorm:"column:article_count"`
	MatchedTagCount     int64      `gorm:"column:matched_tag_count"`
	MatchedArticleCount int64      `gorm:"column:matched_article_count"`
	RecentArticleCount  int64      `gorm:"column:recent_article_count"`
	MatchedTagsRaw      string     `gorm:"column:matched_tags_raw"`
	Score               float64    `gorm:"column:score"`
}

type PreviewArticleItem struct {
	ID          string     `gorm:"column:id" json:"id"`
	Title       string     `gorm:"column:title" json:"title"`
	URL         string     `gorm:"column:url" json:"url"`
	Author      string     `gorm:"column:author" json:"author,omitempty"`
	PublishedAt *time.Time `gorm:"column:published_at" json:"publishedAt"`
	Excerpt     string     `gorm:"column:excerpt" json:"excerpt,omitempty"`
}

type SourcePreview struct {
	Source   ExploreItem          `json:"source"`
	Articles []PreviewArticleItem `json:"articles"`
}

type SubscribeExistingInput struct {
	SourceID           string `json:"sourceId"`
	Name               string `json:"name"`
	FilterMode         string `json:"filterMode,omitempty"`
	IntervalMinutes    int    `json:"intervalMinutes"`
	ReuseWindowMinutes int    `json:"reuseWindowMinutes"`
}

const subscriptionSelect = `SELECT sub.id,sub.source_id,src.kind,sub.name,sub.name_inherited,
	coalesce(src.config->>'feedUrl',src.config->>'url','') AS url,
	src.icon_url,
	coalesce(src.config->>'itemSelector','') AS item_selector,
	coalesce(src.config->>'titleSelector','') AS title_selector,
	sub.enabled,sub.cold_start_pending AND sub.activated_at>now()-interval '48 hours' AS cold_start_pending,
	sub.filter_mode,sub.interval_minutes,sub.reuse_window_minutes,
	CASE WHEN src.kind IN ('rss','web_list') THEN src.interval_minutes
	     ELSE greatest(src.interval_minutes,src.reuse_window_minutes) END AS effective_interval_minutes,
	CASE WHEN src.kind IN ('rss','web_list') THEN least(src.reuse_window_minutes,nullif(?,0))
	     ELSE src.reuse_window_minutes END AS effective_reuse_window_minutes,
	src.last_ok_at AS last_checked_at,src.next_fetch_at,src.health,
	ARRAY(SELECT name FROM (` + tagging.SourceLabelRanking + `) ranked ORDER BY article_count DESC,name,id) AS tags
	FROM user_source_subscriptions sub JOIN sources src ON src.id=sub.source_id`

/** List retrieves all source subscriptions for a given user. */
func (s *Service) List(ctx context.Context, userID int64) ([]Subscription, error) {
	var rows []Subscription
	err := s.db.WithContext(ctx).Raw(subscriptionSelect+` WHERE sub.user_id=? ORDER BY sub.created_at DESC,sub.id`, s.schedule.ManualReuseWindow, userID).Scan(&rows).Error
	if rows == nil {
		rows = []Subscription{}
	}
	now := time.Now()
	for i := range rows {
		rows[i].IconURL = mediaurl.SourceIconDisplayURL(rows[i].IconURL, now, s.imageProxySecret)
	}

	return rows, err
}

/**
 * Recommend generates personalized recommendations of un-subscribed sources based on user's subscribed tags.
 */
func (s *Service) Recommend(ctx context.Context, userID int64, limit int) ([]RecommendedSourceItem, error) {
	if limit <= 0 || limit > 50 {
		limit = 6
	}

	// 读取用户关注的实体与技术主题标签
	var tagIDs []string
	tagErr := s.db.WithContext(ctx).Raw(`
		SELECT DISTINCT coalesce(m.merged_into, tag.id) AS label_id
		FROM user_interests u
		CROSS JOIN LATERAL unnest(coalesce(u.entity_ids, '{}'::text[]) || coalesce(u.label_ids, '{}'::text[])) AS tag(id)
		LEFT JOIN interest_labels m ON m.id = tag.id AND m.status = 'merged' AND m.merged_into IS NOT NULL
		WHERE u.user_id = ?`, userID).Scan(&tagIDs).Error
	if tagErr != nil {
		return nil, tagErr
	}

	// 冷启动：用户未关注任何标签时直接推荐平台热门信源
	if len(tagIDs) == 0 {
		return s.recommendPopular(ctx, userID, nil, limit)
	}

	// 检索与用户关注标签相关且未订阅的公共信源并计算匹配密度
	var matchedRows []recommendQueryRow
	matchQuery := `WITH user_tags AS (
		SELECT id, name FROM interest_labels WHERE id IN ?
	),
	candidate_articles AS (
		SELECT 
			a.source_id,
			a.id AS article_id,
			ail.label_id,
			ut.name AS label_name
		FROM articles a
		JOIN article_interest_labels ail ON ail.article_id = a.id
		JOIN user_tags ut ON ut.id = ail.label_id
		WHERE a.discovered_at >= now() - interval '14 days'
		  AND NOT a.backfill
	),
	source_tag_counts AS (
		SELECT 
			source_id,
			label_id,
			label_name,
			COUNT(DISTINCT article_id) AS article_count
		FROM candidate_articles
		GROUP BY source_id, label_id, label_name
	),
	recent_source_totals AS (
		SELECT 
			source_id,
			COUNT(*) AS recent_count
		FROM articles
		WHERE discovered_at >= now() - interval '14 days'
		  AND NOT backfill
		GROUP BY source_id
	),
	source_aggregated AS (
		SELECT 
			stc.source_id,
			COUNT(DISTINCT stc.label_id) AS matched_tag_count,
			SUM(stc.article_count) AS matched_article_count,
			jsonb_agg(
				jsonb_build_object(
					'labelId', stc.label_id,
					'labelName', stc.label_name,
					'articleCount', stc.article_count
				) ORDER BY stc.article_count DESC
			) AS matched_tags_json
		FROM source_tag_counts stc
		GROUP BY stc.source_id
	)
	SELECT 
		s.id AS source_id,
		s.name,
		s.kind,
		coalesce(s.config->>'feedUrl', s.config->>'url', '') AS url,
		s.health,
		s.last_ok_at AS last_checked_at,
		coalesce(sub_count.count, 0) AS subscriber_count,
		coalesce(art_count.count, 0) AS article_count,
		sa.matched_tag_count,
		sa.matched_article_count,
		coalesce(rst.recent_count, 1) AS recent_article_count,
		sa.matched_tags_json::text AS matched_tags_raw,
		(
			(sa.matched_tag_count * 10 + sa.matched_article_count)::float * 
			(sa.matched_article_count::float / greatest(coalesce(rst.recent_count, 1), 1))
		) AS score
	FROM source_aggregated sa
	JOIN sources s ON s.id = sa.source_id
	LEFT JOIN recent_source_totals rst ON rst.source_id = s.id
	LEFT JOIN (
		SELECT source_id, COUNT(*) AS count 
		FROM user_source_subscriptions 
		WHERE enabled = true 
		GROUP BY source_id
	) sub_count ON sub_count.source_id = s.id
	LEFT JOIN (
		SELECT source_id, COUNT(*) AS count 
		FROM articles 
		GROUP BY source_id
	) art_count ON art_count.source_id = s.id
	WHERE s.kind IN ('rss', 'web_list')
	  AND s.health != 'failing'
	  AND s.id NOT IN (
		SELECT source_id FROM user_source_subscriptions WHERE user_id = ?
	  )
	ORDER BY score DESC, subscriber_count DESC, s.last_ok_at DESC NULLS LAST, s.id ASC
	LIMIT ?`

	err := s.db.WithContext(ctx).Raw(matchQuery, tagIDs, userID, limit).Scan(&matchedRows).Error
	if err != nil {
		return nil, err
	}

	// 组装格式化推荐结果与可信理由
	results := make([]RecommendedSourceItem, 0, limit)
	for _, row := range matchedRows {
		var tags []MatchedTagItem
		if row.MatchedTagsRaw != "" {
			_ = json.Unmarshal([]byte(row.MatchedTagsRaw), &tags)
		}

		if tags == nil {
			tags = []MatchedTagItem{}
		}

		reason := ""
		if len(tags) == 1 {
			reason = fmt.Sprintf("涵盖你关注的标签：%s (%d篇)", tags[0].LabelName, tags[0].ArticleCount)
		} else if len(tags) == 2 {
			reason = fmt.Sprintf("涵盖你关注的 2 个标签：%s (%d篇)、%s (%d篇)", tags[0].LabelName, tags[0].ArticleCount, tags[1].LabelName, tags[1].ArticleCount)
		} else if len(tags) > 2 {
			reason = fmt.Sprintf("涵盖你关注的 %d 个标签：%s (%d篇)、%s (%d篇) 等", len(tags), tags[0].LabelName, tags[0].ArticleCount, tags[1].LabelName, tags[1].ArticleCount)
		}

		displayName := sourcenaming.LegacyDisplayName(row.Kind, row.Name, row.SourceID, row.URL)

		results = append(results, RecommendedSourceItem{
			SourceID:        row.SourceID,
			Name:            displayName,
			Kind:            row.Kind,
			URL:             row.URL,
			Health:          row.Health,
			SubscriberCount: row.SubscriberCount,
			ArticleCount:    row.ArticleCount,
			LastCheckedAt:   row.LastCheckedAt,
			IsSubscribed:    false,
			MatchedTags:     tags,
			Reason:          reason,
			Score:           row.Score,
		})
	}

	// 若匹配信源不足 limit，用平台热门信源补足空位
	if len(results) < limit {
		excludeIDs := make([]string, len(results))
		for i, r := range results {
			excludeIDs[i] = r.SourceID
		}

		needed := limit - len(results)
		popular, popErr := s.recommendPopular(ctx, userID, excludeIDs, needed)
		if popErr == nil && len(popular) > 0 {
			results = append(results, popular...)
		}
	}

	return results, nil
}

/**
 * recommendPopular returns popular healthy un-subscribed sources as cold start or padding.
 */
func (s *Service) recommendPopular(ctx context.Context, userID int64, excludeIDs []string, limit int) ([]RecommendedSourceItem, error) {
	if limit <= 0 {
		return []RecommendedSourceItem{}, nil
	}

	var rows []RecommendedSourceItem
	query := `SELECT 
		s.id AS source_id,
		s.name,
		s.kind,
		coalesce(s.config->>'feedUrl', s.config->>'url', '') AS url,
		s.health,
		s.last_ok_at AS last_checked_at,
		coalesce(sub_count.count, 0) AS subscriber_count,
		coalesce(art_count.count, 0) AS article_count,
		false AS is_subscribed
	FROM sources s
	LEFT JOIN (
		SELECT source_id, COUNT(*) AS count 
		FROM user_source_subscriptions 
		WHERE enabled = true 
		GROUP BY source_id
	) sub_count ON sub_count.source_id = s.id
	LEFT JOIN (
		SELECT source_id, COUNT(*) AS count 
		FROM articles 
		GROUP BY source_id
	) art_count ON art_count.source_id = s.id
	WHERE s.kind IN ('rss', 'web_list')
	  AND s.health != 'failing'
	  AND s.id NOT IN (
		SELECT source_id FROM user_source_subscriptions WHERE user_id = ?
	  )`

	args := []any{userID}
	if len(excludeIDs) > 0 {
		query += ` AND s.id NOT IN ?`
		args = append(args, excludeIDs)
	}

	query += ` ORDER BY subscriber_count DESC, s.last_ok_at DESC NULLS LAST, s.id ASC LIMIT ?`
	args = append(args, limit)

	err := s.db.WithContext(ctx).Raw(query, args...).Scan(&rows).Error
	if err != nil {
		return nil, err
	}

	if rows == nil {
		rows = []RecommendedSourceItem{}
	}

	for i := range rows {
		rows[i].Name = sourcenaming.LegacyDisplayName(rows[i].Kind, rows[i].Name, rows[i].SourceID, rows[i].URL)
		rows[i].MatchedTags = []MatchedTagItem{}
		rows[i].Reason = "平台热门精选信源"
		rows[i].Score = 1.0
	}

	return rows, nil
}

/** Get retrieves a single source subscription by ID for a given user. */
func (s *Service) Get(ctx context.Context, userID, id int64) (Subscription, error) {
	var row Subscription
	err := s.db.WithContext(ctx).Raw(subscriptionSelect+` WHERE sub.user_id=? AND sub.id=?`, s.schedule.ManualReuseWindow, userID, id).Scan(&row).Error
	if err != nil {
		return Subscription{}, err
	}

	var count int64
	if err := s.db.WithContext(ctx).Raw(`SELECT count(*) FROM user_source_subscriptions WHERE user_id=? AND id=?`, userID, id).Row().Scan(&count); err != nil {
		return Subscription{}, err
	}

	if count == 0 {
		return Subscription{}, ErrNotFound
	}

	row.IconURL = mediaurl.SourceIconDisplayURL(row.IconURL, time.Now(), s.imageProxySecret)
	return row, nil
}

/** Explore searches or recommends public sources for users to discover and follow. */
func (s *Service) Explore(ctx context.Context, userID int64, query string, limit, offset int, sortByName bool) ([]ExploreItem, error) {
	if limit <= 0 || limit > 50 {
		limit = 20
	}

	if offset < 0 {
		offset = 0
	}

	query = strings.TrimSpace(query)

	// A directory page keeps its place when subscription counts and fetch timestamps change.
	orderBy := "is_subscribed ASC, subscriber_count DESC, s.last_ok_at DESC NULLS LAST, s.id ASC"
	if sortByName {
		orderBy = "lower(s.name) ASC, s.id ASC"
	}

	var sqlQuery string
	var args []any
	if query == "" {
		// 检索高热度与最新活跃的公共信源（排除失效与单篇投递源）
		sqlQuery = `SELECT 
			s.id AS source_id,
			s.name,
			s.kind,
			coalesce(s.config->>'feedUrl', s.config->>'url', '') AS url,
			s.icon_url,
			s.health,
			s.last_ok_at AS last_checked_at,
			coalesce(sub_count.count, 0) AS subscriber_count,
			coalesce(art_count.count, 0) AS article_count,
			(coalesce(my_sub.id, 0) > 0) AS is_subscribed,
			coalesce(my_sub.id, 0) AS subscription_id
		FROM sources s
		LEFT JOIN (
			SELECT source_id, COUNT(*) AS count 
			FROM user_source_subscriptions 
			WHERE enabled = true 
			GROUP BY source_id
		) sub_count ON sub_count.source_id = s.id
		LEFT JOIN (
			SELECT source_id, COUNT(*) AS count 
			FROM articles 
			GROUP BY source_id
		) art_count ON art_count.source_id = s.id
		LEFT JOIN user_source_subscriptions my_sub ON my_sub.source_id = s.id AND my_sub.user_id = ?
		WHERE s.kind IN ('rss', 'web_list')
		  AND s.health != 'failing'
		ORDER BY ` + orderBy + `
		LIMIT ? OFFSET ?`
		args = []any{
			userID,
			limit,
			offset,
		}
	} else {
		// 模糊搜索：支持匹配信源名称与链接地址
		pattern := "%" + query + "%"
		sqlQuery = `SELECT 
			s.id AS source_id,
			s.name,
			s.kind,
			coalesce(s.config->>'feedUrl', s.config->>'url', '') AS url,
			s.icon_url,
			s.health,
			s.last_ok_at AS last_checked_at,
			coalesce(sub_count.count, 0) AS subscriber_count,
			coalesce(art_count.count, 0) AS article_count,
			(coalesce(my_sub.id, 0) > 0) AS is_subscribed,
			coalesce(my_sub.id, 0) AS subscription_id
		FROM sources s
		LEFT JOIN (
			SELECT source_id, COUNT(*) AS count 
			FROM user_source_subscriptions 
			WHERE enabled = true 
			GROUP BY source_id
		) sub_count ON sub_count.source_id = s.id
		LEFT JOIN (
			SELECT source_id, COUNT(*) AS count 
			FROM articles 
			GROUP BY source_id
		) art_count ON art_count.source_id = s.id
		LEFT JOIN user_source_subscriptions my_sub ON my_sub.source_id = s.id AND my_sub.user_id = ?
		WHERE s.kind IN ('rss', 'web_list')
		  AND s.health != 'failing'
		  AND (s.name ILIKE ? OR coalesce(s.config->>'feedUrl', s.config->>'url', '') ILIKE ?)
		ORDER BY ` + orderBy + `
		LIMIT ? OFFSET ?`
		args = []any{
			userID,
			pattern,
			pattern,
			limit,
			offset,
		}
	}

	var rows []ExploreItem
	err := s.db.WithContext(ctx).Raw(sqlQuery, args...).Scan(&rows).Error
	if rows == nil {
		rows = []ExploreItem{}
	}
	now := time.Now()
	for i := range rows {
		rows[i].Name = sourcenaming.LegacyDisplayName(rows[i].Kind, rows[i].Name, rows[i].SourceID, rows[i].URL)
		rows[i].IconURL = mediaurl.SourceIconDisplayURL(rows[i].IconURL, now, s.imageProxySecret)
	}

	return rows, err
}

/** Preview retrieves public metadata and recent articles for a given source. */
func (s *Service) Preview(ctx context.Context, userID int64, sourceID string) (SourcePreview, error) {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" {
		return SourcePreview{}, ErrNotFound
	}

	// 读取公共信源基本信息与订阅状态
	var item ExploreItem
	err := s.db.WithContext(ctx).Raw(`SELECT 
		s.id AS source_id,
		s.name,
		s.kind,
		coalesce(s.config->>'feedUrl', s.config->>'url', '') AS url,
		s.icon_url,
		s.health,
		s.last_ok_at AS last_checked_at,
		coalesce(sub_count.count, 0) AS subscriber_count,
		coalesce(art_count.count, 0) AS article_count,
		(coalesce(my_sub.id, 0) > 0) AS is_subscribed,
		coalesce(my_sub.id, 0) AS subscription_id
	FROM sources s
	LEFT JOIN (
		SELECT source_id, COUNT(*) AS count 
		FROM user_source_subscriptions 
		WHERE enabled = true 
		GROUP BY source_id
	) sub_count ON sub_count.source_id = s.id
	LEFT JOIN (
		SELECT source_id, COUNT(*) AS count 
		FROM articles 
		GROUP BY source_id
	) art_count ON art_count.source_id = s.id
	LEFT JOIN user_source_subscriptions my_sub ON my_sub.source_id = s.id AND my_sub.user_id = ?
	WHERE s.id = ? AND s.kind IN ('rss', 'web_list')`, userID, sourceID).Scan(&item).Error
	if err != nil {
		return SourcePreview{}, err
	}

	if item.SourceID == "" {
		return SourcePreview{}, ErrNotFound
	}
	item.Name = sourcenaming.LegacyDisplayName(item.Kind, item.Name, item.SourceID, item.URL)
	item.IconURL = mediaurl.SourceIconDisplayURL(item.IconURL, time.Now(), s.imageProxySecret)

	// 读取该信源最近收录的 10 篇文章公开导读
	var articles []PreviewArticleItem
	err = s.db.WithContext(ctx).Raw(`SELECT 
		id,
		title,
		url,
		author,
		published_at,
		excerpt
	FROM articles
	WHERE source_id = ?
	ORDER BY coalesce(published_at, discovered_at) DESC
	LIMIT 10`, sourceID).Scan(&articles).Error
	if err != nil {
		return SourcePreview{}, err
	}

	if articles == nil {
		articles = []PreviewArticleItem{}
	}

	return SourcePreview{
		Source:   item,
		Articles: articles,
	}, nil
}

/** SubscribeExisting allows a user to follow an existing public source with custom settings. */
func (s *Service) SubscribeExisting(ctx context.Context, userID int64, input SubscribeExistingInput) (Subscription, error) {
	sourceID := strings.TrimSpace(input.SourceID)
	if sourceID == "" {
		return Subscription{}, ErrInvalid
	}

	if input.IntervalMinutes <= 0 {
		input.IntervalMinutes = 60
	}

	if input.ReuseWindowMinutes <= 0 {
		input.ReuseWindowMinutes = 10
	}

	var id int64
	var existing bool
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Serialize default-name reads with the worker publishing a new shared name.
		defaultName, err := sharedDisplayName(tx, sourceID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}

		if err != nil {
			return err
		}
		if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM user_source_subscriptions WHERE user_id=? AND source_id=?)`, userID, sourceID).Row().Scan(&existing); err != nil {
			return err
		}

		name := strings.TrimSpace(input.Name)
		if utf8.RuneCountInString(name) > 200 || input.IntervalMinutes > 1440 || input.ReuseWindowMinutes > 1440 {
			return ErrInvalid
		}
		inherited := name == ""
		if inherited {
			name = defaultName
		}

		filterMode := strings.TrimSpace(input.FilterMode)
		if filterMode != "all" {
			filterMode = "label"
		}

		// 插入或更新用户订阅
		if err := tx.Raw(`INSERT INTO user_source_subscriptions AS sub(user_id, source_id, name, name_inherited, filter_mode, interval_minutes, reuse_window_minutes, cold_start_pending)
			VALUES(?, ?, ?, ?, ?, ?, ?, true)
			ON CONFLICT(user_id, source_id)
			DO UPDATE SET name = CASE WHEN excluded.name_inherited AND NOT sub.name_inherited THEN sub.name ELSE excluded.name END,
			name_inherited = sub.name_inherited AND excluded.name_inherited, filter_mode = excluded.filter_mode,
			enabled = true, interval_minutes = excluded.interval_minutes, reuse_window_minutes = excluded.reuse_window_minutes,
			activated_at = CASE WHEN sub.enabled THEN sub.activated_at ELSE now() END, updated_at = now()
			RETURNING id`, userID, sourceID, name, inherited, filterMode, input.IntervalMinutes, input.ReuseWindowMinutes).Row().Scan(&id); err != nil {
			return err
		}

		// 重新计算信源聚合调度周期
		return sourceschedule.Recompute(tx, sourceID, s.schedule)
	})
	if err != nil {
		return Subscription{}, err
	}

	result, err := s.Get(ctx, userID, id)
	if err == nil && !existing {
		s.prepareFirstHot(ctx, userID, result)
	}
	return result, err
}

/** Create registers a new user source subscription. */
func (s *Service) Create(ctx context.Context, userID int64, input Input) (Subscription, error) {
	input = withDefaults(input)
	input.NameInherited = nil
	if err := validate(input); err != nil {
		return Subscription{}, err
	}

	var id int64
	var updatedExisting bool
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		sourceID, _, err := resolveSource(tx, input, userID)
		if err != nil {
			return err
		}
		if err := sourceschedule.Lock(tx, sourceID); err != nil {
			return err
		}
		if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM user_source_subscriptions WHERE user_id=? AND source_id=?)`, userID, sourceID).Row().Scan(&updatedExisting); err != nil {
			return err
		}

		filterMode := strings.TrimSpace(input.FilterMode)
		if filterMode != "all" {
			filterMode = "label"
		}

		if err := tx.Raw(`INSERT INTO user_source_subscriptions AS sub(user_id,source_id,name,filter_mode,interval_minutes,reuse_window_minutes,cold_start_pending)
			VALUES(?,?,?,?,?,?,true) ON CONFLICT(user_id,source_id) DO UPDATE SET name=excluded.name,name_inherited=false,
			filter_mode=excluded.filter_mode,enabled=true,interval_minutes=excluded.interval_minutes,reuse_window_minutes=excluded.reuse_window_minutes,
			activated_at=CASE WHEN sub.enabled THEN sub.activated_at ELSE now() END,updated_at=now() RETURNING id`,
			userID, sourceID, strings.TrimSpace(input.Name), filterMode, input.IntervalMinutes, input.ReuseWindowMinutes).Row().Scan(&id); err != nil {
			return err
		}

		return sourceschedule.Recompute(tx, sourceID, s.schedule)
	})
	if err != nil {
		return Subscription{}, err
	}

	result, err := s.Get(ctx, userID, id)
	result.UpdatedExisting = updatedExisting
	if err == nil && !updatedExisting {
		s.prepareFirstHot(ctx, userID, result)
	}
	return result, err
}

/** withDefaults fills in reasonable default intervals if not specified. */
func withDefaults(input Input) Input {
	if input.Kind == "" {
		input.Kind = "rss"
	}

	if input.IntervalMinutes == 0 {
		input.IntervalMinutes = 60
	}

	if input.ReuseWindowMinutes == 0 {
		input.ReuseWindowMinutes = 10
	}

	if input.FilterMode != "all" {
		input.FilterMode = "label"
	}

	return input
}

/** Update modifies an existing source subscription. */
func (s *Service) Update(ctx context.Context, userID, id int64, input Input) (Subscription, error) {
	if err := validate(input); err != nil {
		return Subscription{}, err
	}

	var sourceChanged bool
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var oldSource string
		if err := tx.Raw(`SELECT source_id FROM user_source_subscriptions WHERE user_id=? AND id=?`, userID, id).Row().Scan(&oldSource); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}

		newSource, _, err := resolveSource(tx, input, userID)
		if err != nil {
			return err
		}
		sourceChanged = oldSource != newSource

		// Lock both plans in the same order when concurrent edits move between them.
		if err := sourceschedule.Lock(tx, min(oldSource, newSource)); err != nil {
			return err
		}
		if oldSource != newSource {
			if err := sourceschedule.Lock(tx, max(oldSource, newSource)); err != nil {
				return err
			}
		}

		var previousName string
		var previousInherited bool
		if err := tx.Raw(`SELECT name,name_inherited FROM user_source_subscriptions WHERE user_id=? AND id=? AND source_id=? FOR UPDATE`, userID, id, oldSource).Row().Scan(&previousName, &previousInherited); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}

		var duplicate int64
		if err := tx.Table("user_source_subscriptions").Where("user_id=? AND source_id=? AND id<>?", userID, newSource, id).Count(&duplicate).Error; err != nil {
			return err
		}

		if duplicate > 0 {
			return ErrAlreadySubscribed
		}

		enabled := true
		if input.Enabled != nil {
			enabled = *input.Enabled
		}

		filterMode := strings.TrimSpace(input.FilterMode)
		if filterMode != "all" {
			filterMode = "label"
		}

		name := strings.TrimSpace(input.Name)
		inherited := previousInherited && name == previousName
		if input.NameInherited != nil {
			inherited = *input.NameInherited
		}
		if inherited {
			name, err = sharedDisplayName(tx, newSource)
			if err != nil {
				return err
			}
		}

		if err := tx.Exec(`UPDATE user_source_subscriptions SET source_id=?,name=?,name_inherited=?,filter_mode=?,enabled=?,interval_minutes=?,reuse_window_minutes=?,
			cold_start_pending=CASE WHEN NOT ? THEN false WHEN source_id<>? THEN true ELSE cold_start_pending END,
			activated_at=CASE WHEN enabled<>? OR source_id<>? THEN now() ELSE activated_at END,updated_at=now() WHERE user_id=? AND id=?`,
			newSource, name, inherited, filterMode, enabled, input.IntervalMinutes, input.ReuseWindowMinutes, enabled, newSource, enabled, newSource, userID, id).Error; err != nil {
			return err
		}

		if oldSource == newSource {
			return sourceschedule.Recompute(tx, newSource, s.schedule)
		}

		if err := sourceschedule.Recompute(tx, oldSource, s.schedule); err != nil {
			return err
		}

		return sourceschedule.Recompute(tx, newSource, s.schedule)
	})
	if err != nil {
		return Subscription{}, err
	}

	result, err := s.Get(ctx, userID, id)
	if err == nil && sourceChanged {
		s.prepareFirstHot(ctx, userID, result)
	}
	return result, err
}

/** SetEnabled pauses or resumes a source subscription. */
func (s *Service) SetEnabled(ctx context.Context, userID, id int64, enabled bool) (Subscription, error) {
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		sourceID, err := lockSubscriptionSource(tx, userID, id)
		if err != nil {
			return err
		}
		result := tx.Exec(`UPDATE user_source_subscriptions SET enabled=?,cold_start_pending=? AND cold_start_pending,
			activated_at=CASE WHEN ? AND NOT enabled THEN now() ELSE activated_at END,updated_at=now()
			WHERE user_id=? AND id=? AND source_id=?`, enabled, enabled, enabled, userID, id, sourceID)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrNotFound
		}

		return sourceschedule.Recompute(tx, sourceID, s.schedule)
	})
	if err != nil {
		return Subscription{}, err
	}

	return s.Get(ctx, userID, id)
}

/** lockSubscriptionSource orders source locks before subscription changes. */
func lockSubscriptionSource(tx *gorm.DB, userID, id int64) (string, error) {
	var sourceID string
	if err := tx.Raw(`SELECT source_id FROM user_source_subscriptions WHERE user_id=? AND id=?`, userID, id).Row().Scan(&sourceID); errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	} else if err != nil {
		return "", err
	}
	return sourceID, sourceschedule.Lock(tx, sourceID)
}

/** Delete removes a user source subscription while keeping historical data intact. */
func (s *Service) Delete(ctx context.Context, userID, id int64) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		sourceID, err := lockSubscriptionSource(tx, userID, id)
		if err != nil {
			return err
		}
		result := tx.Exec(`DELETE FROM user_source_subscriptions WHERE user_id=? AND id=? AND source_id=?`, userID, id, sourceID)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrNotFound
		}

		return sourceschedule.Recompute(tx, sourceID, s.schedule)
	})
}

/** EnqueueFetch enqueues a manual fetch for a subscribed source. */
func (s *Service) EnqueueFetch(ctx context.Context, userID, id int64) (FetchRequest, error) {
	if s.enqueue == nil {
		return FetchRequest{}, errors.New("source fetch queue unavailable")
	}

	var row struct {
		SourceID string `gorm:"column:source_id"`
		Kind     string `gorm:"column:kind"`
	}
	if err := s.db.WithContext(ctx).Raw(`SELECT sub.source_id, src.kind FROM user_source_subscriptions sub JOIN sources src ON src.id=sub.source_id WHERE sub.user_id=? AND sub.id=?`, userID, id).Scan(&row).Error; errors.Is(err, sql.ErrNoRows) || row.SourceID == "" {
		return FetchRequest{}, ErrNotFound
	} else if err != nil {
		return FetchRequest{}, err
	}

	if !s.collectEnabled {
		return FetchRequest{Status: "disabled"}, errors.New("采集功能当前已关闭")
	}

	jobID, err := s.enqueue(ctx, row.SourceID, row.Kind, userID)
	if err != nil {
		return FetchRequest{}, err
	}

	return FetchRequest{
		JobID:  jobID,
		Status: "queued",
	}, nil
}

/** FetchStatus queries the current execution state of a manual fetch job. */
func (s *Service) FetchStatus(ctx context.Context, userID, id, jobID int64) (FetchResult, error) {
	var sourceID string
	if err := s.db.WithContext(ctx).Raw(`SELECT source_id FROM user_source_subscriptions WHERE user_id=? AND id=?`, userID, id).Row().Scan(&sourceID); errors.Is(err, sql.ErrNoRows) {
		return FetchResult{}, ErrNotFound
	} else if err != nil {
		return FetchResult{}, err
	}

	var out FetchResult
	out.JobID = jobID

	var state string
	if err := s.db.WithContext(ctx).Raw(`SELECT state FROM river_job WHERE id=? AND kind='myhot_collect_source' AND args->>'sourceId'=?`, jobID, sourceID).Row().Scan(&state); errors.Is(err, sql.ErrNoRows) {
		return FetchResult{}, ErrNotFound
	} else if err != nil {
		return FetchResult{}, err
	}

	switch state {
	case "available", "pending", "scheduled", "retryable":
		out.Status = "queued"
	case "running":
		out.Status = "running"
	case "completed":
		out.Status = "succeeded"
	case "discarded", "cancelled":
		out.Status = "failed"
	default:
		out.Status = state
	}

	var result struct {
		StartedAt  *time.Time `gorm:"column:started_at"`
		FinishedAt *time.Time `gorm:"column:finished_at"`
		Status     string     `gorm:"column:status"`
		Found      int        `gorm:"column:found_count"`
		New        int        `gorm:"column:new_count"`
		Error      *string    `gorm:"column:error"`
		Detail     []byte     `gorm:"column:detail"`
	}
	if state == "completed" || out.Status == "failed" {
		err := s.db.WithContext(ctx).Raw(`SELECT started_at,finished_at,status,found_count,new_count,error,detail
			FROM fetch_runs WHERE source_id=? AND finished_at IS NOT NULL AND
			(river_job_id=? OR (river_job_id IS NULL AND started_at >= (SELECT created_at FROM river_job WHERE id=?)))
			ORDER BY (river_job_id IS NOT NULL) DESC,id DESC LIMIT 1`, sourceID, jobID, jobID).Scan(&result).Error
		if err != nil {
			return FetchResult{}, err
		}
	}

	out.CheckedAt, out.FoundCount, out.NewCount = result.FinishedAt, result.Found, result.New
	if result.Error != nil {
		out.Error = *result.Error
	}

	var detail struct {
		State     string     `json:"state"`
		CheckedAt *time.Time `json:"checkedAt"`
	}
	if json.Unmarshal(result.Detail, &detail) == nil && detail.State == "reused" {
		out.Status = "reused"
		if detail.CheckedAt != nil {
			out.CheckedAt = detail.CheckedAt
		}
	}

	if state == "completed" && result.Status == "failed" {
		out.Status = "failed"
	}

	if state == "completed" && result.Status == "skipped" {
		out.Status = "reused"
	}

	if out.Status == "succeeded" || out.Status == "reused" {
		var items []FetchItem
		err := s.db.WithContext(ctx).Raw(`SELECT title,url,published_at FROM articles WHERE source_id=? ORDER BY discovered_at DESC,id DESC LIMIT 20`, sourceID).Scan(&items).Error
		if err != nil {
			return FetchResult{}, err
		}

		if items == nil {
			items = []FetchItem{}
		}

		out.Items = items
	}

	return out, nil
}

/** IngestDirect stores a single article directly into the user's isolated external source. */
func (s *Service) IngestDirect(ctx context.Context, userID int64, input IngestInput) (IngestResult, error) {
	if s.materials == nil {
		return IngestResult{}, errors.New("materials service unavailable")
	}

	rawURL := strings.TrimSpace(input.URL)
	if rawURL == "" {
		return IngestResult{}, errors.New("文章链接不能为空")
	}

	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" {
		return IngestResult{}, errors.New("无效的网页地址")
	}

	title := strings.TrimSpace(input.Title)
	if title == "" {
		title = u.Hostname() + u.Path
	}

	sourceID := fmt.Sprintf("ingest-user-%d", userID)

	// Ensure synthetic source and user subscription exist
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`INSERT INTO sources(id,name,kind,config,participation_mode,interval_minutes,reuse_window_minutes,site_fulltext,syndicate_fulltext,enabled,health,next_fetch_at) VALUES(?,'个人手动投递','external','{}'::jsonb,'isolated',1440,60,true,false,true,'ok',NULL) ON CONFLICT (id) DO NOTHING`, sourceID).Error; err != nil {
			return err
		}

		return tx.Exec(`INSERT INTO user_source_subscriptions(user_id,source_id,name,interval_minutes,reuse_window_minutes,enabled) VALUES(?,?,'个人手动投递',1440,60,true) ON CONFLICT (user_id,source_id) DO NOTHING`, userID, sourceID).Error
	})
	if err != nil {
		return IngestResult{}, err
	}

	bodyStatus := "pending"
	if strings.TrimSpace(input.Text) != "" {
		bodyStatus = "ok"
	}

	now := time.Now().UTC()
	identity := "url:" + rawURL

	// Persist material into articles repository
	stored, err := s.materials.Store(ctx, materials.Input{
		SourceID:     sourceID,
		URL:          rawURL,
		IdentityKey:  identity,
		Title:        title,
		Author:       strings.TrimSpace(input.Author),
		Excerpt:      strings.TrimSpace(input.Excerpt),
		BodyText:     strings.TrimSpace(input.Text),
		BodyStatus:   bodyStatus,
		DiscoveredAt: now,
		PublishedAt:  &now,
		Via:          "ingest",
	})
	if err != nil {
		return IngestResult{}, err
	}

	return IngestResult{
		ArticleID: stored.ArticleID,
		Created:   stored.Created,
		Title:     title,
		URL:       rawURL,
	}, nil
}

/** validate checks input parameters for validity. */
func validate(in Input) error {
	name := strings.TrimSpace(in.Name)
	if (name == "" && (in.NameInherited == nil || !*in.NameInherited)) || utf8.RuneCountInString(name) > 200 || in.IntervalMinutes < 1 || in.IntervalMinutes > 1440 || in.ReuseWindowMinutes < 1 || in.ReuseWindowMinutes > 1440 || len(in.URL) > 2048 {
		return ErrInvalid
	}

	if in.Kind != "" && in.Kind != "rss" && in.Kind != "web_list" {
		return ErrInvalid
	}

	if in.FilterMode != "" && in.FilterMode != "label" && in.FilterMode != "all" {
		return ErrInvalid
	}

	u, err := url.Parse(strings.TrimSpace(in.URL))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return ErrInvalid
	}

	return nil
}

/** resolveSource resolves or creates a source based on input kind (rss or web_list). */
func resolveSource(tx *gorm.DB, input Input, userID int64) (string, bool, error) {
	kind := input.Kind
	if kind == "" {
		kind = "rss"
	}

	if kind == "web_list" {
		return resolveWebListSource(tx, input, userID)
	}

	return resolveRSSSource(tx, input.URL, userID)
}

/** resolveWebListSource resolves or inserts a web_list source. */
func resolveWebListSource(tx *gorm.DB, input Input, userID int64) (string, bool, error) {
	rawURL := strings.TrimSpace(input.URL)
	itemSelector := strings.TrimSpace(input.ItemSelector)
	titleSelector := strings.TrimSpace(input.TitleSelector)

	identity := identityFor("web_list:" + rawURL + ":" + itemSelector + ":" + titleSelector)

	if err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtext('myhot:source-identity'),hashtext(?))`, identity).Error; err != nil {
		return "", false, err
	}

	var id string
	err := tx.Raw(`SELECT id FROM sources WHERE kind='web_list' AND collector_identity=?`, identity).Row().Scan(&id)
	if err == nil {
		return id, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}

	id = "web-" + identity[:32]
	configMap := map[string]string{
		"url":           rawURL,
		"itemSelector":  itemSelector,
		"titleSelector": titleSelector,
		"parseMode":     "html",
	}
	configBytes, _ := json.Marshal(configMap)

	return insertNamedSource(tx, id, "web_list", rawURL, identity, configBytes, userID)
}

/** resolveRSSSource resolves or inserts a standard RSS/Atom source. */
func resolveRSSSource(tx *gorm.DB, raw string, userID int64) (string, bool, error) {
	identity := identityFor(raw)
	if err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtext('myhot:rss-identity'),hashtext(?))`, identity).Error; err != nil {
		return "", false, err
	}

	var id string
	err := tx.Raw(`SELECT id FROM sources WHERE kind='rss' AND collector_identity=?`, identity).Row().Scan(&id)
	if err == nil {
		return id, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}

	var legacy []struct {
		ID     string `gorm:"column:id"`
		Config []byte `gorm:"column:config"`
	}
	if err := tx.Raw(`SELECT id,config FROM sources WHERE kind='rss' AND collector_identity IS NULL ORDER BY id`).Scan(&legacy).Error; err != nil {
		return "", false, err
	}

	for _, row := range legacy {
		var config map[string]any
		if err := json.Unmarshal(row.Config, &config); err != nil {
			continue
		}

		address, _ := config["feedUrl"].(string)
		if address == "" {
			address, _ = config["url"].(string)
		}

		if address != "" && identityFor(address) == identity {
			id = row.ID
			break
		}
	}

	if id != "" {
		if err := tx.Exec(`UPDATE sources SET collector_identity=?,participation_mode='isolated' WHERE id=?`, identity, id).Error; err != nil {
			return "", false, err
		}

		return id, false, nil
	}

	id = "rss-" + identity[:32]
	config, _ := json.Marshal(map[string]string{
		"feedUrl": strings.TrimSpace(raw),
	})

	return insertNamedSource(tx, id, "rss", raw, identity, config, userID)
}

/** insertNamedSource creates a shared source and records who requested its first fetch. */
func insertNamedSource(tx *gorm.DB, id, kind, address, identity string, config []byte, userID int64) (string, bool, error) {
	name, err := sourcenaming.ReserveName(tx, id, sourcenaming.Provisional(id, address), "")
	if err != nil {
		return "", false, err
	}
	if err := tx.Exec(`INSERT INTO sources(id,name,kind,config,participation_mode,interval_minutes,reuse_window_minutes,site_fulltext,syndicate_fulltext,enabled,health,next_fetch_at,collector_identity)
		VALUES(?,?,?,?::jsonb,'isolated',60,10,false,false,false,'paused',now(),?)`, id, name, kind, string(config), identity).Error; err != nil {
		return "", false, err
	}
	if err := sourcenaming.Register(tx, id, userID); err != nil {
		return "", false, err
	}
	return id, true, nil
}

/** sharedDisplayName reads the shared name while preventing concurrent inheritance updates. */
func sharedDisplayName(tx *gorm.DB, id string) (string, error) {
	var kind, name, address string
	err := tx.Raw(`SELECT kind,name,coalesce(config->>'feedUrl',config->>'url','')
		FROM sources WHERE id=? AND kind IN ('rss','web_list') FOR NO KEY UPDATE`, id).Row().Scan(&kind, &name, &address)
	return sourcenaming.LegacyDisplayName(kind, name, id, address), err
}

/** identityFor generates a deterministic SHA-256 identity string for a URL or key. */
func identityFor(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		sum := sha256.Sum256([]byte(raw))
		return hex.EncodeToString(sum[:])
	}

	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.Fragment = ""
	u.RawFragment = ""

	if u.Scheme == "http" && strings.HasSuffix(u.Host, ":80") {
		u.Host = strings.TrimSuffix(u.Host, ":80")
	}

	if u.Scheme == "https" && strings.HasSuffix(u.Host, ":443") {
		u.Host = strings.TrimSuffix(u.Host, ":443")
	}

	query := u.Query()
	u.RawQuery = query.Encode()

	sum := sha256.Sum256([]byte(u.String()))
	return hex.EncodeToString(sum[:])
}

func ValidateInput(in Input) error { return validate(in) }
func ParseID(raw string) (int64, error) {
	var id int64
	_, err := fmt.Sscan(raw, &id)
	if err != nil || id < 1 {
		return 0, ErrNotFound
	}
	return id, nil
}
