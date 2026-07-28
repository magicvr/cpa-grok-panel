package application

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/magicvr/cpa-grok-panel/internal/cpaabi"
	"github.com/magicvr/cpa-grok-panel/internal/domain"
	stateinfra "github.com/magicvr/cpa-grok-panel/internal/infrastructure/state"
)

type probeTestHost struct {
	file domain.AuthFile
	doc  cpaabi.AuthDocument
}

func (h *probeTestHost) ListAuthFiles() ([]domain.AuthFile, error) {
	return []domain.AuthFile{h.file}, nil
}
func (h *probeTestHost) GetAuthFile(authIndex string) (cpaabi.AuthDocument, error) {
	if authIndex != h.file.AuthIndex {
		return nil, errAuthNotFound(authIndex)
	}
	return h.doc, nil
}
func (h *probeTestHost) SaveAuthFile(name string, document cpaabi.AuthDocument) error {
	h.file.Name = name
	if p, ok := document["priority"].(float64); ok {
		h.file.Priority = int(p)
	} else if p, ok := document["priority"].(int); ok {
		h.file.Priority = p
	}
	h.doc = document
	return nil
}

func errAuthNotFound(authIndex string) error {
	return &AccountError{Code: "not_found", Message: "missing " + authIndex, HTTPStatus: 404}
}

func newProbeWorkerFixture(t *testing.T, delaySec int) (*ProbeWorker, *stateinfra.Store, *int32) {
	t.Helper()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	store := stateinfra.OpenMemory(now)
	settings := DefaultSettings()
	settings.WatchProbeDelaySeconds = delaySec
	if err := store.Update(func(snapshot *stateinfra.Snapshot) error {
		snapshot.Settings = &settings
		snapshot.Accounts["idx-w"] = domain.AccountState{
			ExactFileName: "xai-w.json",
			Quota:         domain.QuotaSnapshot{ProbeStatus: domain.ProbeStatusLive},
			Failure:       domain.FailureState{ConsecutiveAttributedFailures: 2, DebtScore: 3},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	host := &probeTestHost{
		file: domain.AuthFile{
			AuthIndex: "idx-w", Name: "xai-w.json", Provider: "xai", Type: "xai", AccountType: "oauth",
			Priority: 0, Disabled: false,
		},
		doc: cpaabi.AuthDocument{"priority": 0, "disabled": false},
	}
	accounts := NewAccountsService(host, store, func() time.Time { return now }, settings)
	worker := NewProbeWorker(accounts, store, settings)
	var probes int32
	worker.autoProbe = func(authIndex string) {
		if authIndex == "idx-w" {
			atomic.AddInt32(&probes, 1)
		}
	}
	worker.sleep = func(d time.Duration, stop <-chan struct{}) bool {
		// Instant mock: still observes that delay path was entered when d>0.
		if d < 0 {
			t.Fatalf("negative sleep %v", d)
		}
		select {
		case <-stop:
			return false
		default:
			return true
		}
	}
	return worker, store, &probes
}

func TestWatchProbeDelayZeroProbesImmediately(t *testing.T) {
	worker, store, probes := newProbeWorkerFixture(t, 0)
	var slept int32
	worker.sleep = func(d time.Duration, stop <-chan struct{}) bool {
		atomic.AddInt32(&slept, 1)
		return true
	}
	worker.ProcessJob("idx-w", true)
	if atomic.LoadInt32(probes) != 1 {
		t.Fatalf("probes=%d want 1", atomic.LoadInt32(probes))
	}
	if atomic.LoadInt32(&slept) != 0 {
		t.Fatalf("delay=0 must not sleep, slept calls=%d", atomic.LoadInt32(&slept))
	}
	if status := store.View().Accounts["idx-w"].Quota.ProbeStatus; status != domain.ProbeStatusWatch {
		t.Fatalf("status=%q want watch", status)
	}
}

func TestWatchProbeDelayWaitsThenProbes(t *testing.T) {
	worker, _, probes := newProbeWorkerFixture(t, 15)
	var gotDelay time.Duration
	worker.sleep = func(d time.Duration, stop <-chan struct{}) bool {
		gotDelay = d
		return true
	}
	worker.ProcessJob("idx-w", true)
	if gotDelay != 15*time.Second {
		t.Fatalf("delay=%v want 15s", gotDelay)
	}
	if atomic.LoadInt32(probes) != 1 {
		t.Fatalf("probes=%d want 1", atomic.LoadInt32(probes))
	}
}

func TestWatchProbeDelaySkipsWhenHealedDuringWait(t *testing.T) {
	worker, store, probes := newProbeWorkerFixture(t, 15)
	worker.sleep = func(d time.Duration, stop <-chan struct{}) bool {
		// Simulate success heal during the delay window.
		if err := store.Update(func(snapshot *stateinfra.Snapshot) error {
			state := snapshot.Accounts["idx-w"]
			state.Quota.ProbeStatus = domain.ProbeStatusLive
			state.Failure.ConsecutiveAttributedFailures = 0
			state.Failure.DebtScore = 0
			snapshot.Accounts["idx-w"] = state
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return true
	}
	worker.ProcessJob("idx-w", true)
	if atomic.LoadInt32(probes) != 0 {
		t.Fatalf("healed account must skip auto probe, probes=%d", atomic.LoadInt32(probes))
	}
}

func TestWatchProbeDelayInterruptedByStop(t *testing.T) {
	worker, _, probes := newProbeWorkerFixture(t, 30)
	worker.sleep = func(d time.Duration, stop <-chan struct{}) bool {
		return false // stop fired
	}
	worker.ProcessJob("idx-w", true)
	if atomic.LoadInt32(probes) != 0 {
		t.Fatalf("stop during delay must skip probe, probes=%d", atomic.LoadInt32(probes))
	}
}

func TestPlainEnqueueProbeIgnoresWatchDelay(t *testing.T) {
	worker, _, probes := newProbeWorkerFixture(t, 15)
	var slept int32
	worker.sleep = func(d time.Duration, stop <-chan struct{}) bool {
		atomic.AddInt32(&slept, 1)
		return true
	}
	// Non-watch auto probe path (EnqueueProbe) must not wait.
	worker.ProcessJob("idx-w", false)
	if atomic.LoadInt32(&slept) != 0 {
		t.Fatalf("plain probe must not sleep, slept=%d", atomic.LoadInt32(&slept))
	}
	if atomic.LoadInt32(probes) != 1 {
		t.Fatalf("probes=%d want 1", atomic.LoadInt32(probes))
	}
}

func TestNormalizeSettingsClampsWatchProbeDelay(t *testing.T) {
	s := DefaultSettings()
	if s.WatchProbeDelaySeconds != 15 {
		t.Fatalf("default delay=%d want 15", s.WatchProbeDelaySeconds)
	}
	s.WatchProbeDelaySeconds = -3
	s = NormalizeSettings(s)
	if s.WatchProbeDelaySeconds != 0 {
		t.Fatalf("negative clamped to 0, got %d", s.WatchProbeDelaySeconds)
	}
	s.WatchProbeDelaySeconds = 999
	s = NormalizeSettings(s)
	if s.WatchProbeDelaySeconds != 600 {
		t.Fatalf("over max clamped to 600, got %d", s.WatchProbeDelaySeconds)
	}
}
