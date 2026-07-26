package application

import (
	"sync"
	"time"

	"github.com/magicvr/cpa-grok-panel/internal/domain"
	stateinfra "github.com/magicvr/cpa-grok-panel/internal/infrastructure/state"
)

const healRetryInterval = 15 * time.Second

// DemotionWorker applies success-heal priority writes (priority_live).
// Name kept for runtime wiring compatibility.
//
// Heals are tracked in a pending set instead of a drop-on-full channel: a
// failed or dropped priority write is retried on the next tick until it
// succeeds or the heal is superseded (probe status no longer live) — otherwise
// a transient host error would leave the account marked live in plugin state
// while CPA still routes it at a demoted priority, with nothing to fix it.
type DemotionWorker struct {
	accounts         *AccountsService
	store            *stateinfra.Store
	settingsFallback Settings
	signal           chan struct{}
	stop             chan struct{}
	done             chan struct{}
	once             sync.Once
	mu               sync.Mutex
	pending          map[string]struct{}
}

func NewDemotionWorker(accounts *AccountsService, store *stateinfra.Store, settings Settings) *DemotionWorker {
	return &DemotionWorker{
		accounts: accounts, store: store, settingsFallback: NormalizeSettings(settings),
		signal:  make(chan struct{}, 1),
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
		pending: make(map[string]struct{}),
	}
}

func (worker *DemotionWorker) Start() {
	go worker.run()
}

func (worker *DemotionWorker) Enqueue(authIndex string) {
	if authIndex == "" {
		return
	}
	worker.mu.Lock()
	worker.pending[authIndex] = struct{}{}
	worker.mu.Unlock()
	select {
	case worker.signal <- struct{}{}:
	default:
	}
}

func (worker *DemotionWorker) Stop() {
	worker.once.Do(func() { close(worker.stop) })
	<-worker.done
}

// ProcessPending applies every pending heal once. Exported for tests; the run
// loop calls it on Enqueue signals and every healRetryInterval.
func (worker *DemotionWorker) ProcessPending() {
	worker.mu.Lock()
	batch := make([]string, 0, len(worker.pending))
	for authIndex := range worker.pending {
		batch = append(batch, authIndex)
	}
	worker.mu.Unlock()
	for _, authIndex := range batch {
		state := worker.store.View().Accounts[authIndex]
		if !domain.IsLiveProbe(state.Quota.ProbeStatus) {
			// Superseded: a later failure/probe moved the account off live.
			worker.forget(authIndex)
			continue
		}
		if _, err := worker.accounts.ApplyAliveStatus(authIndex, domain.ProbeStatusLive, true); err == nil {
			worker.forget(authIndex)
			continue
		} else if code := AsAccountError(err).Code; code == "account_not_found" || code == "unsupported_account" || code == "account_mapping_changed" {
			worker.forget(authIndex)
		}
		// Transient errors keep the heal pending; the next tick retries.
	}
}

func (worker *DemotionWorker) forget(authIndex string) {
	worker.mu.Lock()
	delete(worker.pending, authIndex)
	worker.mu.Unlock()
}

func (worker *DemotionWorker) run() {
	defer close(worker.done)
	ticker := time.NewTicker(healRetryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-worker.signal:
			worker.ProcessPending()
		case <-ticker.C:
			worker.ProcessPending()
		case <-worker.stop:
			return
		}
	}
}

func (worker *DemotionWorker) settings() Settings {
	if settings := worker.store.View().Settings; settings != nil {
		return NormalizeSettings(*settings)
	}
	return NormalizeSettings(worker.settingsFallback)
}
