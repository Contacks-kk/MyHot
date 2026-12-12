package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"aihot/backend-go/internal/provider"
	"github.com/redis/go-redis/v9"
	"github.com/riverqueue/river"
)

// Keep only counters and deadlines in the shared store.
type circuit struct {
	Failures int
	Level    int
	Blocked  bool
	Until    time.Time
	Probe    time.Time
}

type modelGate struct {
	client     *redis.Client
	mu         sync.Mutex
	local      map[string]circuit
	localUntil time.Time
}

/** change serializes a short state transition across workers, with local protection on Redis errors. */
func (g *modelGate) change(ctx context.Context, user int64, version int, edit func(*circuit)) circuit {
	key := fmt.Sprintf("myhot:model:gate:%d:%d", user, version)
	var result circuit
	if g.client != nil {
		timeout, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		for range 8 {
			err := g.client.Watch(timeout, func(tx *redis.Tx) error {
				var c circuit
				raw, err := tx.Get(timeout, key).Bytes()
				if err == nil {
					if err = json.Unmarshal(raw, &c); err != nil {
						return err
					}
				} else if !errors.Is(err, redis.Nil) {
					return err
				}
				before := c
				if edit != nil {
					edit(&c)
				}
				result = c
				if c == before {
					return nil
				}
				data, _ := json.Marshal(c)
				_, err = tx.TxPipelined(timeout, func(p redis.Pipeliner) error {
					if c == (circuit{}) {
						p.Del(timeout, key)
					} else {
						p.Set(timeout, key, data, 48*time.Hour)
					}
					return nil
				})
				return err
			}, key)
			if err == nil {
				return result
			}
			if !errors.Is(err, redis.TxFailedErr) {
				break
			}
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.local == nil || !g.localUntil.After(time.Now()) {
		g.local = make(map[string]circuit)
		g.localUntil = time.Now().Add(time.Hour)
	}
	result = g.local[key]
	if edit != nil {
		edit(&result)
		if result == (circuit{}) {
			delete(g.local, key)
		} else {
			g.local[key] = result
		}
	}
	return result
}

/** admit leases a single half-open probe, without charging waiting jobs. */
func (g *modelGate) admit(ctx context.Context, user int64, version int, now time.Time) (time.Time, error) {
	var lease time.Time
	c := g.change(ctx, user, version, func(c *circuit) {
		lease = time.Time{}
		if !c.Blocked && c.Level > 0 && !c.Until.After(now) && !c.Probe.After(now) {
			lease = now.Add(90 * time.Second)
			c.Probe = lease
		}
	})
	if c.Blocked {
		return lease, river.JobSnooze(10 * time.Minute)
	}
	if c.Until.After(now) {
		return lease, river.JobSnooze(c.Until.Sub(now))
	}
	if c.Probe.After(now) && lease.IsZero() {
		return lease, river.JobSnooze(c.Probe.Sub(now))
	}
	return lease, nil
}

/** observe records only the result of an admitted call, ignoring late concurrent failures. */
func (g *modelGate) observe(ctx context.Context, user int64, version int, lease time.Time, callErr error) {
	g.change(ctx, user, version, func(c *circuit) {
		if c.Blocked || (c.Level > 0 && (lease.IsZero() || !lease.Equal(c.Probe))) {
			return
		}
		if callErr == nil || outputFailure(callErr.Error()) {
			*c = circuit{}
			return
		}
		var failure *provider.Error
		if errors.As(callErr, &failure) && !failure.Retryable {
			c.Blocked = true
			return
		}
		c.Failures++
		if c.Failures >= 5 {
			c.Level = min(c.Level+1, 3)
			c.Probe = time.Time{}
			c.Until = time.Now().Add([]time.Duration{0, 10 * time.Minute, 30 * time.Minute, time.Hour}[c.Level])
		}
	})
}

/** nextBudget spreads deferred tasks after the next Beijing midnight. */
func nextBudget(now time.Time) time.Time {
	start, _ := shanghaiDayStartUTC(now)
	return start.Add(24*time.Hour + 5*time.Minute + rand.N(5*time.Minute))
}

/** retryAt calculates the next bounded River retry without occupying a worker. */
func retryAt(attempt int, err error) time.Time {
	steps := []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute, time.Hour, 2 * time.Hour}
	wait := steps[min(max(1, attempt), len(steps))-1]
	var upstream *provider.Error
	if errors.As(err, &upstream) && upstream.RetryAfter > 0 {
		wait = upstream.RetryAfter
	}
	return time.Now().Add(wait + rand.N(wait/10+1))
}

/** NextRetry applies the personal retry schedule to article jobs. */
func (w *ArticleWorker) NextRetry(j *river.Job[ArticleArgs]) time.Time {
	return j.Args.retryTime
}

/** NextRetry applies the same schedule to failed screening batches. */
func (w *TriageBatchWorker) NextRetry(j *river.Job[TriageBatchArgs]) time.Time {
	return j.Args.retryTime
}

/** guardedCall reserves one budget slot immediately before the outbound request. */
func (s *Service) guardedCall(ctx context.Context, user int64, version int, purpose, articleID, logical, prompt string, cfg provider.Config) (int64, provider.Completion, error) {
	var empty provider.Completion
	now := time.Now()
	start, err := shanghaiDayStartUTC(now)
	if err != nil {
		return 0, empty, err
	}
	used, err := s.repository.DailyModelCallCount(ctx, user, start)
	if err != nil {
		return 0, empty, err
	}
	if used >= s.dailyCallLimit() {
		return 0, empty, errDailyQuotaReached
	}
	lease, err := s.gate.admit(ctx, user, version, now)
	if err != nil {
		return 0, empty, err
	}
	receipt, err := s.startQuotaReceipt(ctx, user, purpose, articleID, cfg.Model, logical, prompt, start)
	if err != nil {
		if !lease.IsZero() {
			s.gate.change(ctx, user, version, func(c *circuit) {
				if c.Probe.Equal(lease) {
					c.Probe = time.Time{}
				}
			})
		}
		return 0, empty, err
	}
	out, callErr := modelCall(s.chat, ctx, cfg, prompt)
	// Malformed completions are response errors, not invalid credentials.
	if callErr != nil && (callErr.Error() == "模型服务返回格式不兼容" || callErr.Error() == "模型服务返回了空内容") {
		callErr = errors.New("模型输出字段无效")
	}
	s.gate.observe(ctx, user, version, lease, callErr)
	if callErr != nil {
		if err = s.finishReceipt(ctx, receipt, out.Usage, callErr); err != nil {
			return receipt, out, &permanentJobError{cause: errUncertain}
		}
	}
	return receipt, out, callErr
}

var errUncertain = errors.New("模型调用结果待核实")

/** retryDecision separates model failures from local waits and ambiguous outcomes. */
func retryDecision(err error, attempt int, until time.Time, nextTime *time.Time) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, errDailyQuotaReached) {
		next := nextBudget(time.Now())
		if !until.IsZero() && !next.Before(until) {
			return river.JobCancel(errors.New("文章超出恢复时限"))
		}
		return river.JobSnooze(time.Until(next))
	}
	var wait *river.JobSnoozeError
	if errors.As(err, &wait) {
		if !until.IsZero() && time.Now().Add(wait.Duration).After(until) {
			return river.JobCancel(errors.New("文章超出恢复时限"))
		}
		return err
	}
	*nextTime = retryAt(attempt, err)
	if !until.IsZero() && nextTime.After(until) {
		return river.JobCancel(err)
	}
	return callJobError(err)
}

/** outputFailure classifies invalid model output separately from transport errors. */
func outputFailure(msg string) bool {
	return strings.HasPrefix(msg, "模型输出") || strings.HasPrefix(msg, "模型初筛") || strings.Contains(msg, "JSON")
}
