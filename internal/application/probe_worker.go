package application

import (
	"sync"
	"time"

	"github.com/magicvr/cpa-grok-panel/internal/domain"
	stateinfra "github.com/magicvr/cpa-grok-panel/internal/infrastructure/state"
)

const (
	probeQueueSize    = 256
	probeScanInterval = 30 * time.Second
	// autoProbeCooldown bounds token cost when a broken account keeps crossing
	// the debt threshold: at most one auto probe per account per window.
	autoProbeCooldown = 2 * time.Minute
)

type probeJob struct {
	authIndex  string
	applyWatch bool
}

// ProbeWorker runs automatic alive probes from debt-triggered enqueue.
// v0.8.2: it also applies the debt-triggered watch tier asynchronously so
// usage.handle never blocks on host priority writes.
type ProbeWorker struct {
	accounts      *AccountsService
	store         *stateinfra.Store
	queue         chan probeJob
	stop          chan struct{}
	done          chan struct{}
	once          sync.Once
	interval      time.Duration
	lastAutoProbe map[string]time.Time // touched only by the run goroutine / ProcessJob callers in tests
}

func NewProbeWorker(accounts *AccountsService, store *stateinfra.Store) *ProbeWorker {
	return &ProbeWorker{
		accounts:      accounts,
		store:         store,
		queue:         make(chan probeJob, probeQueueSize),
		stop:          make(chan struct{}),
		done:          make(chan struct{}),
		interval:      probeScanInterval,
		lastAutoProbe: make(map[string]time.Time),
	}
}

func (worker *ProbeWorker) Start() {
	go worker.run()
}

func (worker *ProbeWorker) EnqueueProbe(authIndex string) {
	worker.enqueue(authIndex, false)
}

// EnqueueWatchProbe schedules the debt-triggered watch write followed by an
// auto probe. UsageService picks this up via the watchProbeEnqueuer interface.
func (worker *ProbeWorker) EnqueueWatchProbe(authIndex string) {
	worker.enqueue(authIndex, true)
}

func (worker *ProbeWorker) enqueue(authIndex string, applyWatch bool) {
	if authIndex == "" {
		return
	}
	// Never auto-probe dead accounts.
	probe := worker.store.View().Accounts[authIndex].Quota.ProbeStatus
	if domain.NormalizeProbeStatus(probe, 0) == domain.ProbeStatusDead {
		return
	}
	select {
	case worker.queue <- probeJob{authIndex: authIndex, applyWatch: applyWatch}:
	default:
	}
}

func (worker *ProbeWorker) Stop() {
	worker.once.Do(func() { close(worker.stop) })
	<-worker.done
}

func (worker *ProbeWorker) ProcessOnce() {
	// v0.7.0: no scheduled NextProbeAt scan.
}

// DecideAutoWatchProbe evaluates a debt-triggered job against the account
// state at processing time. Exported for tests.
//
//   - dead: frozen — no watch, no probe.
//   - live with no consecutive failures: a success healed the account between
//     enqueue and processing — the watch request is stale, skip entirely.
//   - already unhealthy (watch/invalid/throttled/error): keep the current
//     (worse or equal) tier — writing watch would raise a known-bad account's
//     priority — but still probe to re-classify.
//   - live/unknown: apply watch, then probe.
func DecideAutoWatchProbe(state domain.AccountState) (applyWatch, probe bool) {
	status := domain.NormalizeProbeStatus(state.Quota.ProbeStatus, state.Quota.ProbeHTTP)
	if status == domain.ProbeStatusDead {
		return false, false
	}
	if domain.IsLiveProbe(status) && state.Failure.ConsecutiveAttributedFailures == 0 {
		return false, false
	}
	return !domain.IsUnhealthyProbe(status), true
}

func (worker *ProbeWorker) processJob(job probeJob) {
	state := worker.store.View().Accounts[job.authIndex]
	if job.applyWatch {
		applyWatch, probe := DecideAutoWatchProbe(state)
		if applyWatch {
			// Errors are tolerated: the probe below re-binds priority anyway.
			_, _ = worker.accounts.ApplyAliveStatus(job.authIndex, domain.ProbeStatusWatch, false)
		}
		if !probe {
			return
		}
	} else if domain.NormalizeProbeStatus(state.Quota.ProbeStatus, state.Quota.ProbeHTTP) == domain.ProbeStatusDead {
		return
	}
	if last, ok := worker.lastAutoProbe[job.authIndex]; ok && time.Since(last) < autoProbeCooldown {
		return
	}
	worker.lastAutoProbe[job.authIndex] = time.Now()
	_, _ = worker.accounts.ProbeAccount(job.authIndex, "", domain.ProbeSourceAuto)
}

func (worker *ProbeWorker) run() {
	defer close(worker.done)
	ticker := time.NewTicker(worker.interval)
	defer ticker.Stop()
	for {
		select {
		case job := <-worker.queue:
			worker.processJob(job)
		case <-ticker.C:
			// reserved for future periodic work
		case <-worker.stop:
			return
		}
	}
}
