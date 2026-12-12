package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
)

var (
	ErrModelChanged     = errors.New("模型配置已变化，请刷新并重新确认")
	ErrRecoveryMissing  = errors.New("恢复任务不存在")
	ErrRecoveryDisabled = errors.New("个人模型处理未开启")
	httpReason          = regexp.MustCompile(`^模型服务返回 HTTP [0-9]{3}$`)
)

type ModelHealth struct {
	Model         string     `json:"model"`
	Provider      string     `json:"provider"`
	Version       int        `json:"version"`
	State         string     `json:"state"`
	Used          int        `json:"used"`
	Limit         int        `json:"limit"`
	Succeeded     int        `json:"succeeded"`
	Failed        int        `json:"failed"`
	LastSuccess   *time.Time `json:"lastSuccess"`
	LastError     string     `json:"lastError"`
	TestSucceeded int        `json:"testSucceeded"`
	TestFailed    int        `json:"testFailed"`
	Until         *time.Time `json:"until,omitempty"`
	DailyFailed   bool       `json:"dailyFailed"`
}

type RecoveryArticle struct {
	ArticleID string    `json:"articleId"`
	Title     string    `json:"title"`
	Source    string    `json:"source"`
	ExpiresAt time.Time `json:"expiresAt"`
}

type RecoveryItem struct {
	ID        int64             `json:"id"`
	Batch     bool              `json:"batch"`
	Articles  []RecoveryArticle `json:"articles"`
	State     string            `json:"state"`
	Reason    string            `json:"reason"`
	FailedAt  *time.Time        `json:"failedAt"`
	Next      *time.Time        `json:"next,omitempty"`
	Retryable bool              `json:"retryable"`
}
type RecoveryView struct {
	Health  ModelHealth    `json:"health"`
	Items   []RecoveryItem `json:"items"`
	Singles int            `json:"singles"`
	Batches int            `json:"batches"`
	HasMore bool           `json:"hasMore"`
}
type RecoveryProgress struct {
	Pending   int `json:"pending"`
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
}
type RecoveryResult struct {
	JobID    int64 `json:"jobId"`
	Accepted int   `json:"accepted"`
	Skipped  int   `json:"skipped"`
}

/** safeReason never exposes provider response bodies, URLs, or arbitrary stored errors. */
func safeReason(msg string) string {
	switch {
	case msg == "" || httpReason.MatchString(msg):
		return msg
	case outputFailure(msg):
		return "模型输出格式无效"
	case strings.Contains(msg, "持久化") || msg == errUncertain.Error():
		return errUncertain.Error()
	default:
		return "模型调用失败"
	}
}

/** ModelHealth reports rolling usage and the active saved configuration's gate. */
func (s *Service) ModelHealth(ctx context.Context, user int64) (ModelHealth, error) {
	start, err := shanghaiDayStartUTC(time.Now())
	if err != nil {
		return ModelHealth{}, err
	}
	h, err := s.repository.health(ctx, user, start)
	if err != nil {
		return ModelHealth{}, err
	}
	h.Limit = s.dailyCallLimit()
	endpoint, _ := url.Parse(h.Provider)
	h.Provider = ""
	if endpoint != nil {
		h.Provider = endpoint.Host
	}
	c := s.gate.change(ctx, user, h.Version, nil)
	switch {
	case !s.config.PersonalizationEnabled || !s.config.ModelCallsEnabled:
		h.State = "disabled"
	case c.Blocked:
		h.State = "blocked"
	case c.Until.After(time.Now()):
		h.State = "open"
		h.Until = &c.Until
	case c.Level > 0:
		h.State = "probe"
	}
	return h, nil
}

/** view classifies terminal paid failures separately from scheduled waits and unknown outcomes. */
func (r recoveryRecord) view(version int) RecoveryItem {
	item := RecoveryItem{
		ID:       r.ID,
		Batch:    r.Kind == (TriageBatchArgs{}).Kind(),
		Articles: r.Items,
		State:    "waiting",
		Reason:   safeReason(r.Reason),
		FailedAt: r.FailureAt,
	}
	var args ArticleArgs
	_ = json.Unmarshal(r.Raw, &args)
	terminal := r.State == "discarded" || r.State == "cancelled" || r.State == "completed"
	switch {
	case r.Status == "pending" && r.State != "running" || item.Reason == errUncertain.Error():
		item.State = "uncertain"
		item.Reason = errUncertain.Error()
	case terminal && r.Status == "failed":
		item.State = "manual"
		item.Retryable = true
		if version != args.ModelVersion {
			item.State = "changed"
		}
	case r.State == "running":
		item.State = "running"
	case !terminal:
		item.Next = &r.Scheduled
		if args.Deferred && r.Status == "" {
			item.State = "budget"
		}
	}
	return item
}

/** Recovery lists eligible tasks without enqueueing work during page reads. */
func (s *Service) Recovery(ctx context.Context, user int64, page int) (RecoveryView, error) {
	h, err := s.ModelHealth(ctx, user)
	if err != nil {
		return RecoveryView{}, err
	}
	rows, err := s.repository.records(ctx, s.repository.pool, user)
	if err != nil {
		return RecoveryView{}, err
	}
	out := RecoveryView{
		Health:  h,
		Items:   []RecoveryItem{},
		HasMore: len(rows) > page*20,
	}
	for i, row := range rows {
		item := row.view(h.Version)
		if item.Batch {
			out.Batches++
		} else {
			out.Singles++
		}
		if i >= (page-1)*20 && i < page*20 {
			out.Items = append(out.Items, item)
		}
	}
	return out, nil
}

/** RecoveryProgress reads the user's private group without revealing other users' IDs. */
func (s *Service) RecoveryProgress(ctx context.Context, user, id int64) (RecoveryProgress, error) {
	return s.repository.progress(ctx, user, id)
}

/** confirmedJob rebuilds only the original candidates and binds the user's explicit consent. */
func (r recoveryRecord) confirmedJob(version int, group int64) (river.JobArgs, error) {
	info := RecoveryInfo{
		Policy:           1,
		OriginalTime:     r.Created.UnixMicro(),
		OriginalID:       r.PaidID,
		GroupID:          group,
		ConfirmedVersion: version,
		Origin:           "manual",
	}
	if r.Kind == (ArticleArgs{}).Kind() {
		var a ArticleArgs
		if err := json.Unmarshal(r.Raw, &a); err != nil {
			return nil, err
		}
		if a.OriginalTime > 0 {
			info.OriginalTime = a.OriginalTime
		}
		a.RecoveryInfo = info
		a.ModelVersion = version
		return a, nil
	}
	var b TriageBatchArgs
	if err := json.Unmarshal(r.Raw, &b); err != nil {
		return nil, err
	}
	b.ModelVersion = version
	if b.OriginalTime > 0 {
		info.OriginalTime = b.OriginalTime
	}
	b.RecoveryInfo = info
	b.Items = slices.DeleteFunc(b.Items, func(x TriageCandidate) bool {
		return !slices.ContainsFunc(r.Items, func(i RecoveryArticle) bool { return i.ArticleID == x.ArticleID })
	})
	return b, nil
}

/** Recover atomically registers the user's group and every authorized child. */
func (s *Service) Recover(ctx context.Context, user int64, ids []int64, version int) (RecoveryResult, error) {
	var out RecoveryResult
	if !s.config.PersonalizationEnabled || !s.config.ModelCallsEnabled {
		return out, ErrRecoveryDisabled
	}
	client, err := river.NewClient(riverpgxv5.New(s.repository.pool), &river.Config{})
	if err != nil {
		return out, err
	}
	err = s.repository.lockRecovery(ctx, user, version, func(tx pgx.Tx, rows []recoveryRecord) error {
		selected := make([]recoveryRecord, 0, len(ids))
		var group RecoveryArgs
		group.UserID = user
		for _, row := range rows {
			if slices.Contains(ids, row.ID) && row.view(version).Retryable {
				selected = append(selected, row)
				group.TaskIDs = append(group.TaskIDs, row.ID)
			}
		}
		if len(selected) == 0 {
			return nil
		}
		parent, err := client.InsertTx(ctx, tx, group, nil)
		if err != nil {
			return err
		}
		out.JobID = parent.Job.ID
		for _, row := range selected {
			args, err := row.confirmedJob(version, out.JobID)
			if err != nil {
				return err
			}
			res, err := client.InsertTx(ctx, tx, args, personalOpts(RecoveryInfo{}, 4))
			if err != nil {
				return err
			}
			if !res.UniqueSkippedAsDuplicate {
				out.Accepted++
			}
		}
		return nil
	})
	out.Skipped = len(ids) - out.Accepted
	return out, err
}
