package api

import (
	"context"
	"errors"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/providerquota"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	sharedQuotaParallel     = 4
	sharedQuotaPollInterval = 10 * time.Second
	sharedQuotaRetryMin     = 30 * time.Second
	sharedQuotaRetryMax     = 5 * time.Minute
	sharedQuotaRequestWait  = time.Second
)

type sharedQuotaSupervisor struct {
	manager     *auth.Manager
	fetch       func(context.Context, *config.Config, *auth.Auth) ([]providerquota.Window, error)
	claudeUsage *providerquota.ClaudeUsageCache
	poll        time.Duration
	wake        chan struct{}
	demand      chan sharedQuotaDemand

	mu           sync.Mutex
	enabled      bool
	proxyURL     string
	maxAge       string
	configCtx    context.Context
	configCancel context.CancelFunc
	cancel       context.CancelFunc
	done         chan struct{}
	stopped      bool
}

func newSharedQuotaSupervisor(manager *auth.Manager, cfg *config.Config) *sharedQuotaSupervisor {
	if manager == nil {
		return nil
	}
	return &sharedQuotaSupervisor{
		manager: manager, fetch: providerquota.Fetch, poll: sharedQuotaPollInterval,
		enabled: cfg.Tenancy.Enabled, proxyURL: cfg.ProxyURL, maxAge: cfg.Tenancy.SharedQuotaObservationMaxAge,
		wake: make(chan struct{}, 1), demand: make(chan sharedQuotaDemand),
	}
}

type sharedQuotaDemand struct {
	ctx  context.Context
	ids  map[string]struct{}
	done chan bool
}

func (s *sharedQuotaSupervisor) requestProbe(ctx context.Context, ids map[string]struct{}) bool {
	s.mu.Lock()
	done := s.done
	enabled := s.enabled && !s.stopped
	s.mu.Unlock()
	if done == nil || !enabled {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, sharedQuotaRequestWait)
	defer cancel()
	request := sharedQuotaDemand{ctx: ctx, ids: ids, done: make(chan bool, 1)}
	select {
	case s.demand <- request:
	case <-done:
		return false
	case <-ctx.Done():
		return false
	}
	select {
	case observed := <-request.done:
		return observed
	case <-done:
		return false
	case <-ctx.Done():
		return false
	}
}

func (s *sharedQuotaSupervisor) setConfig(cfg *config.Config) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.enabled == cfg.Tenancy.Enabled && s.proxyURL == cfg.ProxyURL && s.maxAge == cfg.Tenancy.SharedQuotaObservationMaxAge {
		return
	}
	s.enabled, s.proxyURL = cfg.Tenancy.Enabled, cfg.ProxyURL
	s.maxAge = cfg.Tenancy.SharedQuotaObservationMaxAge
	if s.configCancel != nil {
		s.configCancel()
		s.configCtx, s.configCancel = nil, nil
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *sharedQuotaSupervisor) start(ctx context.Context) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || s.cancel != nil {
		return
	}
	ctx, s.cancel = context.WithCancel(ctx)
	s.done = make(chan struct{})
	go func() {
		defer close(s.done)
		s.run(ctx)
	}()
}

func (s *sharedQuotaSupervisor) stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.stopped = true
	if s.cancel != nil {
		s.cancel()
	}
	done := s.done
	s.mu.Unlock()
	if done != nil {
		<-done
	}
}

type sharedQuotaJob struct {
	target auth.SharedProviderQuotaTarget
	cfg    *config.Config
	ctx    context.Context
	cancel context.CancelFunc
}

type sharedQuotaResult struct {
	job        sharedQuotaJob
	observedAt time.Time
	windows    []providerquota.Window
	err        error
	retryAt    time.Time
}

type sharedQuotaRetry struct {
	epoch, revision uint64
	delay           time.Duration
	due             time.Time
}

type sharedQuotaOutcome uint8

const (
	sharedQuotaDiscarded sharedQuotaOutcome = iota
	sharedQuotaFailed
	sharedQuotaMissingWeekly
	sharedQuotaObservedWeekly
	sharedQuotaOutcomeCount
)

func (s *sharedQuotaSupervisor) run(ctx context.Context) {
	ticker := time.NewTicker(s.poll)
	defer ticker.Stop()
	results := make(chan sharedQuotaResult, sharedQuotaParallel)
	var workers sync.WaitGroup
	defer workers.Wait()

	running := make(map[string]sharedQuotaJob)
	retries := make(map[string]sharedQuotaRetry)
	waiters := make(map[chan bool]sharedQuotaDemand)
	queue, cfg, configCtx := s.queue(ctx, running, retries, nil)
	var outcomes [sharedQuotaOutcomeCount]int
	report := func() {
		if outcomes[sharedQuotaObservedWeekly]+outcomes[sharedQuotaMissingWeekly]+outcomes[sharedQuotaFailed] == 0 {
			return
		}
		log.WithFields(log.Fields{
			"credentials_with_weekly_quota":    outcomes[sharedQuotaObservedWeekly],
			"credentials_missing_weekly_quota": outcomes[sharedQuotaMissingWeekly],
			"probe_failures":                   outcomes[sharedQuotaFailed],
		}).Info("Refreshed shared provider quota")
		clear(outcomes[:])
	}
	defer report()
	for {
		for len(queue) > 0 && len(running) < sharedQuotaParallel && configCtx.Err() == nil {
			target := queue[0]
			queue = queue[1:]
			jobCtx, cancel := context.WithCancel(configCtx)
			job := sharedQuotaJob{target: target, cfg: cfg, ctx: jobCtx, cancel: cancel}
			running[target.Credential.ID] = job
			workers.Go(func() {
				result := s.probe(job)
				select {
				case results <- result:
				case <-ctx.Done():
				}
			})
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			report()
			for done, request := range waiters {
				if request.ctx.Err() != nil {
					delete(waiters, done)
				}
			}
			queue, cfg, configCtx = s.queue(ctx, running, retries, nil)
		case <-s.wake:
			clear(retries)
			queue, cfg, configCtx = s.queue(ctx, running, retries, nil)
		case request := <-s.demand:
			queue, cfg, configCtx = s.queue(ctx, running, retries, request.ids)
			scheduleSharedQuotaDemand(request, queue, running, waiters)
		case result := <-results:
			id := result.job.target.Credential.ID
			delete(running, id)
			outcome := s.acceptResult(result, retries)
			outcomes[outcome]++
			result.job.cancel()
			var observed *auth.Auth
			if len(waiters) > 0 && outcome == sharedQuotaObservedWeekly {
				observed, _ = s.manager.GetByID(id)
			}
			for done, request := range waiters {
				if request.ctx.Err() != nil {
					delete(waiters, done)
					continue
				}
				if _, requested := request.ids[id]; requested {
					delete(request.ids, id)
					eligible := observed != nil && s.manager.AllowsRequestSharing(request.ctx, observed)
					if eligible || len(request.ids) == 0 {
						done <- eligible
						delete(waiters, done)
					}
				}
			}
		}
	}
}

func scheduleSharedQuotaDemand(request sharedQuotaDemand, queue []auth.SharedProviderQuotaTarget, running map[string]sharedQuotaJob, waiters map[chan bool]sharedQuotaDemand) {
	if request.ctx.Err() != nil {
		return
	}
	pending := make(map[string]struct{})
	for id := range request.ids {
		if _, active := running[id]; active {
			pending[id] = struct{}{}
		}
	}
	for _, target := range queue {
		id := target.Credential.ID
		if _, requested := request.ids[id]; requested {
			pending[id] = struct{}{}
		}
	}
	if len(pending) == 0 {
		request.done <- false
		return
	}
	sort.SliceStable(queue, func(i, j int) bool {
		_, first := pending[queue[i].Credential.ID]
		_, second := pending[queue[j].Credential.ID]
		return first && !second
	})
	request.ids = pending
	waiters[request.done] = request
}

func (s *sharedQuotaSupervisor) queue(
	ctx context.Context, running map[string]sharedQuotaJob, retries map[string]sharedQuotaRetry, requested map[string]struct{},
) ([]auth.SharedProviderQuotaTarget, *config.Config, context.Context) {
	s.mu.Lock()
	enabled, proxyURL, maxAge := s.enabled, s.proxyURL, s.maxAge
	if s.configCtx == nil {
		s.configCtx, s.configCancel = context.WithCancel(ctx)
	}
	configCtx := s.configCtx
	s.mu.Unlock()
	if !enabled {
		return nil, nil, configCtx
	}
	cfg := &config.Config{}
	cfg.ProxyURL = proxyURL
	cfg.Tenancy.SharedQuotaObservationMaxAge = maxAge
	now := time.Now()
	targets := s.manager.SharedProviderQuotaTargets()
	known := make(map[string]auth.SharedProviderQuotaTarget, len(targets))
	queue := targets[:0]
	for _, target := range targets {
		id := target.Credential.ID
		known[id] = target
		_, demand := requested[id]
		if _, pending := running[id]; pending || (target.RefreshAt.After(now) && !(demand && target.Credential.Provider == "claude")) {
			continue
		}
		retry := retries[id]
		if retry.epoch == target.Credential.RegistrationEpoch && retry.revision == target.Revision && retry.due.After(now) {
			continue
		}
		queue = append(queue, target)
	}
	for id, probe := range running {
		if target, ok := known[id]; !ok || target.Credential.RegistrationEpoch != probe.target.Credential.RegistrationEpoch ||
			target.Revision != probe.target.Revision {
			probe.cancel()
		}
	}
	for id, retry := range retries {
		if target, ok := known[id]; !ok || target.Credential.RegistrationEpoch != retry.epoch || target.Revision != retry.revision {
			delete(retries, id)
		}
	}
	sort.Slice(queue, func(i, j int) bool {
		if queue[i].RefreshAt.Equal(queue[j].RefreshAt) {
			return queue[i].Credential.ID < queue[j].Credential.ID
		}
		return queue[i].RefreshAt.Before(queue[j].RefreshAt)
	})
	return queue, cfg, configCtx
}

func (s *sharedQuotaSupervisor) probe(job sharedQuotaJob) sharedQuotaResult {
	result := sharedQuotaResult{job: job}
	if job.ctx.Err() != nil || !s.manager.SharedProviderQuotaProbeCurrent(job.target.Credential) {
		result.err = context.Canceled
		return result
	}
	result.observedAt = time.Now()
	if s.claudeUsage != nil && job.target.Credential.Provider == "claude" {
		usage, err := s.claudeUsage.Read(job.ctx, job.cfg, job.target.Credential)
		result.windows, result.err, result.retryAt = usage.Windows, err, usage.RetryAt
		if err == nil {
			result.observedAt = usage.ObservedAt
		}
		return result
	}
	result.windows, result.err = s.fetch(job.ctx, job.cfg, job.target.Credential)
	return result
}

func (s *sharedQuotaSupervisor) acceptResult(result sharedQuotaResult, retries map[string]sharedQuotaRetry) sharedQuotaOutcome {
	target := result.job.target
	credential := target.Credential
	s.mu.Lock()
	defer s.mu.Unlock()
	if result.job.ctx.Err() != nil || result.observedAt.IsZero() {
		return sharedQuotaDiscarded
	}
	if result.err != nil {
		retry := retries[credential.ID]
		if retry.epoch != credential.RegistrationEpoch || retry.revision != target.Revision {
			retry = sharedQuotaRetry{epoch: credential.RegistrationEpoch, revision: target.Revision}
		}
		retry.delay = min(max(retry.delay*2, sharedQuotaRetryMin), sharedQuotaRetryMax)
		retry.due = time.Now().Add(retry.delay)
		if errors.Is(result.err, providerquota.ErrUsageRateLimited) && result.retryAt.After(retry.due) {
			retry.due = result.retryAt
		}
		retries[credential.ID] = retry
		return sharedQuotaFailed
	}
	delete(retries, credential.ID)
	windows, weeklyKnown := normalizedSharedQuotaWindows(result.windows, result.observedAt)
	if !s.manager.ObserveSharedProviderQuota(credential, result.observedAt, windows) {
		return sharedQuotaDiscarded
	}
	if !weeklyKnown {
		return sharedQuotaMissingWeekly
	}
	return sharedQuotaObservedWeekly
}

func normalizedSharedQuotaWindows(windows []providerquota.Window, observedAt time.Time) ([]auth.SharedQuotaWindow, bool) {
	const weeklySeconds = int64(7 * 24 * time.Hour / time.Second)
	const shortSeconds = int64(5 * time.Hour / time.Second)
	normalized := make([]auth.SharedQuotaWindow, 0, len(windows))
	weeklyKnown := false
	weeklyCount := 0
	for _, window := range windows {
		switch window.WindowSeconds {
		case 0:
			// Codex may supply a slot without a window duration. Its position
			// alone doesn't establish which entitlement is being measured.
			return nil, false
		case weeklySeconds, shortSeconds:
			next := auth.SharedQuotaWindow{
				Period:      time.Duration(window.WindowSeconds) * time.Second,
				UsedPercent: math.NaN(),
			}
			if window.UsedPercent != nil {
				next.UsedPercent = *window.UsedPercent
			}
			if window.ResetAt != nil {
				next.ResetAt = *window.ResetAt
			}
			next.Inactive = window.Inactive && window.WindowSeconds == shortSeconds
			if window.WindowSeconds == weeklySeconds {
				weeklyCount++
				weeklyKnown = next.ResetAt.After(observedAt) && next.UsedPercent >= 0 && next.UsedPercent <= 100
			}
			normalized = append(normalized, next)
		}
	}
	return normalized, weeklyKnown && weeklyCount == 1
}
